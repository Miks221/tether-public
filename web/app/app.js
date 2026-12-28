// tether PWA: one device identity, one or more paired computers (nodes).
// The page is served either by a node on the tailnet (it talks to that
// node over /ws and pairs with an 8-digit code) or by the relay (it talks
// to each node through the relay, end to end encrypted, and pairs with a
// link; design D6, D9). /config.json, which only the relay has, tells the
// two apart. Every request is an Ed25519-signed protocol req for the node
// it goes to; storage is tether.v2 (store.js), keys are keys.js's. Data
// from a node is only ever placed with textContent.

import { b64, newNonce, signRequestWith, unb64 } from "./sign.js";
import * as store from "./store.js";
import * as keys from "./keys.js";
import { classify, clientURL, fingerprint, nodeIdOf, pairProof, parsePairLink } from "./relay.js";
import { parseShareLink, shareProof } from "./share.js";
import { ClosedError, NodeKeyError, RefusedError, MODE_PAIRING, MODE_SESSION, clientSigningBytes, connect, fromWebSocket } from "./e2e.js";
import { ATTACH_ACTION, HOSTS, HOST_IDS, askShortened, callGuarded, conversationGone, convHash, deviceLabel, errorRawMuted, errorText, grantCommand, hostOf, knownDevice, nodeRaw, parseConversation, pictureCap, rememberDevices, takesPictures } from "./hosts.js";
import { choice as shortChoice, loadFamilies, parse as parseShortcode, resolve } from "./shortcode.js";
import { attachments, nextWarnMB, warnMB } from "./attach.js";
import { mountPluginSection } from "./plugins.js";
import { appendBubbles, askDoneNode, bubbleNode, copyText, groupNodes, liveTail, markTitle, markTurnEnds, partialLine, prependBubbles, sourceShift, toggleRow } from "./bubbles.js";
import { acceptsActivity, activityRow, activityWords, hostCounts, hostMark, markSeen, nextRecentHours, paintActivity, recentHours, toolKind, workDots, workMark } from "./activity.js";
import { actionButton, actionGroup, el, iconButton, settingRow, shortWhen, switchField, uiIcon } from "./dom.js";
import { isApprovalNotice, mountApprovals, paintApprovals } from "./approvals.js";
import { classicTree, desktopLayout, toneElement, toneEnabled, toneTree } from "./tone-components.js";
import { menuSelect } from "./dropdown.js";
import { autoMax, autoText, dropImages, nextAutoMax, watchImages } from "./images.js";
import { usageControl } from "./usage.js";
import { cameraErrorText, pairingLinkOnly, scanForLink } from "./scan.js";
import * as conn from "./conn.js";
import * as nav from "./nav.js";
import * as gesture from "./gesture.js";
import { cancelAnims, deferWorkspacePaint, flipList, foldWorkspace, glideSelection, heightOpen, leaveOut, measureList, popScale, riseIn, stopListMotion } from "./motion.js";
import * as reorder from "./reorder.js";
import { paint as paintDevices } from "./devices.js";
import { mountLogin, unmountLogin } from "./login.js";
import { lastAssistantPlain, paintQuickReplies } from "./quick-replies.js";

// The family table is fetched once. A shortcode typed before it arrives is
// read again when the table lands.
const familiesReady = loadFamilies().catch(() => {});

const VERSION = 2;
const CLOSE_VERSION = 4409; // the node does not speak this page's protocol version
const NODE_ID = /^dev_[A-Z2-7]{24}$/;
const CALL_TIMEOUT = 60000;
const enc = new TextEncoder();
const dec = new TextDecoder();

// takePairFragment takes a pairing link's fragment out of the address bar
// and the history. It runs before anything else, and again on every hash
// change (a link opened in the tab that already shows the page).
function takePairFragment() {
  const h = location.hash;
  if (!h.startsWith("#pair=")) return "";
  history.replaceState(null, "", location.pathname + location.search);
  return h;
}
function takeShareFragment() {
  const h = location.hash;
  if (!h.startsWith("#share=")) return "";
  history.replaceState(null, "", location.pathname + location.search);
  return h;
}
let pairFragment = takePairFragment();
let shareFragment = takeShareFragment();
// a link opened while boot still awaits: taken out at once, offered by boot
const takeEarlyFragment = () => {
  pairFragment = takePairFragment() || pairFragment;
  shareFragment = takeShareFragment() || shareFragment;
};
window.addEventListener("hashchange", takeEarlyFragment);

// Why the page stopped talking to a node: a short line for the status bar
// and the whole story for the toast.
const STOPPED = {
  version: { status: "版本不符，请刷新页面", text: "这个页面与电脑上的 tether 协议版本不同：请刷新页面；仍不行就升级电脑上的 tether" },
  node: { status: "电脑身份不符，请重新配对", text: "这台电脑与配对时的不是同一个 node，没有发出任何请求：在「设置 › 设备」里重置本机密钥，再重新配对" },
  key: { status: "电脑公钥不符，请重新配对", text: "这台电脑出示的公钥与配对时记下的不同，已停止连接、没有发出任何请求：在电脑上重新运行 tether pair，核对指纹后重新配对" },
  refused: { status: "电脑不再接受本机，请重新配对", text: "电脑拒绝了这台设备（可能已在电脑上撤销）：在电脑上重新运行 tether pair 后重新配对" },
};

// What the status bar says when the page could not even tell where it is
// served from. What it says of a node is conn.js's (display, label).
const ORIGIN_DOWN = "relay 连不上，正在重试";

// --- small DOM helpers -----------------------------------------------------

const $ = (id) => document.getElementById(id);
const view = () => $("view");

let toastTimer = 0;
let toastOwner = null;
function toast(text, kind, extra, owner = null) {
  toastOwner = owner;
  const t = $("toast");
  const said = text == null ? "" : String(text);
  if (extra) t.replaceChildren(document.createTextNode(said), el("span", { class: "hint" }, String(extra)));
  else t.textContent = said;
  t.dataset.kind = kind || "";
  t.hidden = false;
  showMotionToast();
  clearTimeout(toastTimer);
  toastTimer = setTimeout(hideMotionToast, kind === "error" ? 6000 : 3000);
}

function toastNotice(r) {
  if (r && typeof r.approval_notice === "string" && r.approval_notice) toast(r.approval_notice);
}

// callManaged runs a page-initiated gated action. pending_approval waits on
// confirm.changed for that auth.<id>.<digest> card, then this same device
// reads its own result via approval.get (never another device's).
function armAuthWait(link, confirmId) {
  let settle;
  const p = new Promise((res) => { settle = res; });
  if (!confirmId) return { p, drop() {} };
  if (!link.authWaiters) link.authWaiters = new Map();
  const fn = (state) => settle(state);
  const list = link.authWaiters.get(confirmId) || [];
  list.push(fn);
  link.authWaiters.set(confirmId, list);
  return {
    p,
    drop() {
      const cur = link.authWaiters.get(confirmId) || [];
      link.authWaiters.set(confirmId, cur.filter((x) => x !== fn));
    },
  };
}

async function callManaged(link, action, args, onWait) {
  const r = await link.call(action, args);
  toastNotice(r);
  if (!r || !r.pending_approval) return r;
  if (onWait) onWait(r);
  const until = Number(r.expires) || (Date.now() + 5 * 60 * 1000);
  const wait = armAuthWait(link, r.confirm_id || "");
  try {
    while (Date.now() < until) {
      const got = await link.call("approval.get", { id: r.pending_approval, wait_ms: 0 });
      if (got.state === "approved") {
        const out = got.result && typeof got.result === "object" && !Array.isArray(got.result) ? got.result : {};
        toastNotice(out);
        return out;
      }
      if (got.state === "rejected") throw new Error("已拒绝");
      if (got.state === "expired") throw new Error("已过期");
      const left = until - Date.now();
      if (left <= 0) break;
      await Promise.race([wait.p, new Promise((res) => setTimeout(res, Math.min(left, 8000)))]);
    }
    throw new Error("已过期");
  } finally {
    wait.drop();
  }
}

// writeClipboard puts text on the clipboard. A page served over plain http
// (a tailnet address) has no navigator.clipboard, so it falls back to a
// selected textarea and the copy command.
async function writeClipboard(text) {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch { /* fall back below */ }
  const area = el("textarea", { class: "clip-area", readonly: true, "aria-hidden": "true" });
  area.value = text;
  document.body.append(area);
  area.select();
  area.setSelectionRange(0, text.length);
  let ok = false;
  try { ok = document.execCommand("copy"); } catch { ok = false; }
  area.remove();
  return ok;
}

// copyTurn is Cursor's Copy message: the turn's last reply as markdown, the
// button showing a check for a moment.
async function copyTurn(button) {
  const text = copyText(button);
  if (!text) return;
  const ok = await writeClipboard(text);
  if (!ok) {
    toast("复制失败", "error");
    return;
  }
  toast("已复制到剪贴板");
  button.dataset.copied = "";
  button.setAttribute("aria-label", "已复制");
  button.replaceChildren(uiIcon("check"));
  popScale(button);
  clearTimeout(button._copied);
  button._copied = setTimeout(() => {
    delete button.dataset.copied;
    button.setAttribute("aria-label", "复制这条回复");
    button.replaceChildren(uiIcon("copy"));
  }, 2000);
}

// busy runs an action from a button: loading while it runs, then success or
// error for a moment.
async function busy(button, fn) {
  if (button.dataset.state === "loading") return undefined;
  // A retry supersedes this button's own failure, never an unrelated notice.
  if (toastOwner === button) {
    clearTimeout(toastTimer);
    finishMotionToast();
  }
  button.dataset.state = "loading";
  button.disabled = true;
  try {
    const out = await fn();
    button.dataset.state = "success";
    return out;
  } catch (e) {
    if (conn.notConnected(e)) {
      // the node is away: nothing was sent and nothing is wrong. What was typed stays, and one calm line says so
      delete button.dataset.state;
      toast(conn.NOT_YET);
      return undefined;
    }
    button.dataset.state = "error";
    toast(errorText(e), "error", errorRawMuted(e), button);
    return undefined;
  } finally {
    button.disabled = false;
    setTimeout(() => {
      if (button.dataset.state !== "loading") delete button.dataset.state;
    }, 1500);
  }
}

function when(ms) {
  if (!ms) return "";
  const d = new Date(ms);
  const now = new Date();
  const hm = d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
  return d.toDateString() === now.toDateString() ? hm : `${d.getMonth() + 1}-${d.getDate()} ${hm}`;
}

// The times on the list's rows say how long ago. They are written again
// while the page stays open, and at once when it comes back into view.
// The list itself is read again on a slower beat, so a new order and new
// times show without waiting for a push. A read the page just made is
// left alone, so a gesture that checks one refresh is not doubled.
function refreshTimes() {
  for (const time of document.querySelectorAll(".approval-time")) time.textContent = shortWhen(Number(time.dataset.updated));
  for (const li of document.querySelectorAll(":is(#conv-list, #notice-list, #notice-history) > li[data-updated]")) {
    const when = li.querySelector(".when");
    if (when) when.textContent = shortWhen(Number(li.dataset.updated));
  }
}
let listAskedAt = 0;
const LIST_POLL_MS = 30000;
setInterval(() => {
  refreshTimes();
  if (document.visibilityState !== "visible" || (route().name !== "list" && !nav.listView())) return;
  const link = cur();
  if (!link?.ready) return;
  if (Date.now() - listAskedAt < LIST_POLL_MS - 5000) return;
  loadList(link).catch(() => {});
}, 15000);
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible") refreshTimes();
});

function baseName(p) {
  return (p || "").replace(/[\\/]+$/, "").split(/[\\/]/).pop() || "";
}

// Display casing only; workspace identities and request paths stay verbatim.
function displayPath(path) {
  return path.replace(/^[a-z]:(?=[\\/]|$)/, drive => drive.toUpperCase());
}

// convKey keys what the page remembers per conversation (titles, update
// times): an id belongs to one host only.
const convKey = (host, id) => host + "/" + id;
// readKey names the open conversation of a view for what nav.js remembers of the reader's place in it.
const readKey = (s) => `${s.link.node.id || "-"}|${convKey(s.host, s.id)}`;

// hostCall asks a link for one of a host's verbs (list, read, send, stop,
// respond). Cursor's reads and sends go straight through. Its stop and
// respond are granted by name, so they take the same guard as the other
// hosts (hosts.js): a refusal says what to run on the computer, and what a
// person taps is always sent, so granting it and tapping again works. What
// the page asks for by itself (lists, reads) is not sent again once refused.
const TAPPED = new Set(["send", "stop", "resume", "respond", "new", "open"]);
function hostCall(link, host, verb, args) {
  const action = hostOf(host).actions[verb];
  if (!action) return Promise.reject(new Error(`${hostOf(host).label} 没有这个操作`));
  const named = host === "cursor" && (verb === "stop" || verb === "respond");
  if (host === "cursor" && !named) return link.call(action, args);
  return callGuarded(link, action, args, state.device.id, { manual: TAPPED.has(verb) });
}
// tapCall sends an action a person tapped, outside the host verbs, through
// the same guard: a refusal says what to run on the computer.
const tapCall = (link, action, args) => callGuarded(link, action, args, state.device.id, { manual: true });
// guardedCall is the same for what the page asks by itself unless manual.
const guardedCall = (link, action, args, manual) => callGuarded(link, action, args, state.device.id, { manual });

// AHEAD is what a relay connection may ask for in the same breath as its
// hello (Link.sendAhead): the event subscriptions, the status, and each
// host's list and read. They only read. Anything that changes something on
// the computer waits for the node's hello.
const AHEAD = new Set(["conversation.subscribe", HOSTS.cursor.actions.status, "share.subscribe", "share.info", "share.read", ...HOST_IDS.flatMap((h) => [HOSTS[h].actions.list, HOSTS[h].actions.read])]);
// aheadKey is one request as its asker names it: the action and its arguments, whatever order they were written in.
const aheadKey = (action, args) => action + "\n" + JSON.stringify(args || {}, Object.keys(args || {}).sort());

// --- where the page is, and who it is --------------------------------------

let origin = "direct"; // "relay" when the relay served the page
let originDown = false; // the /config.json fallback did not answer: the origin is failing (never set when the page carries its origin)
let state = null; // tether.v2
let sign = null; // sign(bytes) with the device's key
let keyProblem = ""; // why there is no sign

// whichOrigin reads the page's <meta name="tether-origin"> (web.go writes
// it: "relay" or "direct"). A page without it asks /config.json, and when
// that does not answer, the stored nodes say which page this was; today
// every page has the meta, so this is a fallback.
async function whichOrigin() {
  const meta = document.querySelector('meta[name="tether-origin"]');
  const kind = meta ? meta.getAttribute("content") : "";
  if (kind === "relay" || kind === "direct") return kind;
  try {
    const res = await fetch("/config.json", { cache: "no-store" });
    if (res.status === 404) return "direct";
    if (res.ok) {
      const c = await res.json().catch(() => null);
      return c && c.relay === true ? "relay" : "direct";
    }
  } catch (e) {
    // unreachable
  }
  originDown = true;
  const s = store.load(localStorage, location.origin);
  return s && s.nodes.some((n) => n.via === "relay") ? "relay" : "direct";
}

function save() {
  store.save(localStorage, state);
}

// loadSigner loads the device's key. Until it is loaded, sign is a
// function that waits for it, so that the links may connect meanwhile
// (the first signature is for C2, a round trip away); a key that cannot be
// loaded leaves sign null and keyProblem set.
let signerLoads = 0; // a later loadSigner (a new pairing) wins over one still loading
async function loadSigner() {
  const load = ++signerLoads;
  sign = null;
  keyProblem = "";
  if (!state) return;
  const loading = keys.signer(state.device);
  loading.catch(() => {});
  sign = (bytes) => loading.then((s) => s(bytes));
  try {
    const s = await loading;
    if (load === signerLoads) sign = s;
  } catch (e) {
    if (load !== signerLoads) return;
    sign = null;
    keyProblem = e.message;
  }
}

// --- tailnet pairing ---------------------------------------------------------

async function pair(code, name) {
  const kp = globalThis.nacl.sign.keyPair();
  const res = await fetch("/pair", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code, public_key: b64(kp.publicKey), name, kind: "phone" }),
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) {
    if (res.status === 429) throw new Error("尝试次数太多，5 分钟后再试");
    if (res.status === 403) throw new Error("配对码不对、已用过或已过期，请在电脑上重新运行 tether pair");
    throw new Error((body.error && body.error.message) || `配对失败（HTTP ${res.status}）`);
  }
  // the first hello names a node that did not say who it is
  const node = NODE_ID.test(body.node_id || "") ? body.node_id : "";
  state = {
    device: { pk: b64(kp.publicKey), sk: b64(kp.secretKey), id: body.device_id, key_storage: "exportable", name },
    nodes: [{ id: node, pub: "", name: "", url: location.origin, via: "direct" }],
    current: node,
  };
  save();
  await loadSigner();
  return body;
}

// --- relay pairing -----------------------------------------------------------

// pairErrorText says why a pairing through the relay did not go through.
function pairErrorText(err, received) {
  if (err instanceof NodeKeyError) return "电脑出示的公钥与配对链接里的不符，已停止配对、没有发出配对信息。请在电脑上重新运行 tether pair，核对指纹后再试";
  if (err instanceof RefusedError) return "电脑拒绝了这次配对：链接已用过、已过期或不对。请在电脑上重新运行 tether pair";
  const how = classify(err, received);
  if (err instanceof ClosedError && err.code === 4401) return "配对窗口已关闭：链接已用过或已过期。请在电脑上重新运行 tether pair";
  if (how.stop === "version") return STOPPED.version.text;
  if (how.state === "offline") return "电脑离线：确认电脑上的 tether 在运行、已连上 relay，再重试";
  if (how.state === "unreachable") return "relay 连不上：检查网络后重试";
  if (how.state === "busy") return "尝试次数太多，稍后再试";
  return "配对没有完成，请重试";
}

// pairThroughRelay pairs with the node a link names (design D6): a
// pairing-mode session whose C2 proves the link's secret and the device's
// key; the node ends it after N2, and the node is then pinned with its id
// and key.
async function pairThroughRelay(p, made) {
  await ensureDevice(made);
  try {
    await relayPairing(p.node, p.key, (h2) => pairProof(p.secret, h2, unb64(state.device.pk)));
  } catch (err) {
    throw new Error(pairErrorText(err.cause || err, err.received));
  }
  for (const l of links.filter((x) => x.node.id === p.node)) dropLink(l);
  store.addNode(state, { id: p.node, pub: p.keyB64, name: p.name, url: location.origin, via: "relay" });
  save();
  startLinks();
}

// ensureDevice keeps a device made for this page when it has none yet.
async function ensureDevice(made) {
  if (!state) {
    await keys.keep(made);
    state = { device: made.device, nodes: [], current: "" };
    save();
  }
  await loadSigner();
  if (!sign) throw new Error(keyProblem);
  requestPersistence();
}

// relayPairing runs a pairing-mode session with a node pinned by id and key;
// proof(h2) is the C2's proof (a link secret's HMAC or a passkey assertion).
// It returns the name the node gave in N2. A failure is thrown with the
// e2e error as cause and what the relay sent as received.
async function relayPairing(nodeId, nodeKey, proof, extra) {
  const device = extra?.device || state.device;
  const signFn = extra?.sign || sign;
  const ws = new WebSocket(clientURL(nodeId, true));
  const conn = fromWebSocket(ws);
  let session;
  try {
    session = await connect(conn, {
      mode: MODE_PAIRING,
      nodeId,
      nodeKey,
      pairing: async (h2) => ({
        pub: device.pk,
        name: device.name || (extra ? "访客" : "设备"),
        key_storage: device.key_storage,
        proof: await proof(h2),
        sig: b64(await signFn(clientSigningBytes(h2))),
      }),
    });
  } catch (err) {
    const e = new Error("pairing failed", { cause: err });
    e.received = conn.received();
    throw e;
  }
  const name = session.nodeName;
  session.close();
  return name;
}

// requestPersistence asks the browser not to evict this page's storage (the
// device key) when the phone runs low on space. Asked once per load.
let persistAsked = false;
function requestPersistence() {
  if (persistAsked || !navigator.storage || !navigator.storage.persist) return;
  persistAsked = true;
  navigator.storage.persist().catch(() => {});
}

// --- passkeys ------------------------------------------------------------------
// A passkey (in iCloud Keychain or 1Password) approves new devices: once it
// is registered with the nodes (passkey.register, granted per device), a
// page with no device, or a new browser, pairs with every node that trusts
// it after one Face ID, without a link. The assertion signs this page's new
// device key and the time; each node checks it and pairs the device with
// the default grants. Node keys come from the relay's list of nodes taking
// pairings; the relay serves this page anyway.

const PASSKEY_PREFIX = "tether-passkey-pair-v1\n";
const PASSKEYS = "tether.passkeys"; // [{id, key, name}] this page registered, to register with more nodes

function b64url(bytes) {
  return b64(bytes).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function passkeysAvailable() {
  // the iOS shell's web view has no associated domain for passkeys: only the
  // page itself (Safari, the home screen app) offers them
  return origin === "relay" && !document.documentElement.hasAttribute("data-tether-shell") && !!window.PublicKeyCredential && !!navigator.credentials;
}

function knownPasskeys() {
  try {
    const v = JSON.parse(localStorage.getItem(PASSKEYS) || "[]");
    return Array.isArray(v) ? v.filter((p) => p && typeof p.id === "string" && typeof p.key === "string") : [];
  } catch {
    return [];
  }
}

async function passkeyChallenge(pub, ts) {
  const t = new Uint8Array(8);
  new DataView(t.buffer).setBigUint64(0, BigInt(ts));
  const prefix = new TextEncoder().encode(PASSKEY_PREFIX);
  const all = new Uint8Array(prefix.length + pub.length + 8);
  all.set(prefix, 0);
  all.set(pub, prefix.length);
  all.set(t, prefix.length + pub.length);
  return new Uint8Array(await crypto.subtle.digest("SHA-256", all));
}

// createPasskey makes a passkey for this relay host and registers it with
// every node this page is connected to.
async function createPasskey(label) {
  const cred = await navigator.credentials.create({
    publicKey: {
      rp: { id: location.hostname, name: "tether" },
      user: { id: crypto.getRandomValues(new Uint8Array(16)), name: "tether", displayName: "tether" },
      challenge: crypto.getRandomValues(new Uint8Array(32)),
      pubKeyCredParams: [{ type: "public-key", alg: -7 }],
      authenticatorSelection: { residentKey: "required", requireResidentKey: true, userVerification: "required" },
      excludeCredentials: knownPasskeys().map((p) => ({ type: "public-key", id: unb64(p.id.replace(/-/g, "+").replace(/_/g, "/") + "===".slice((p.id.length + 3) % 4)) })),
      attestation: "none",
      timeout: 120000,
    },
  });
  const spki = cred && cred.response && cred.response.getPublicKey && cred.response.getPublicKey();
  if (!spki) throw new Error("这个通行密钥提供方没给出公钥，换 iCloud 钥匙串或 1Password 再试");
  const p = { id: b64url(new Uint8Array(cred.rawId)), key: b64url(new Uint8Array(spki)), name: label || "通行密钥" };
  const list = knownPasskeys().filter((x) => x.id !== p.id);
  list.push(p);
  localStorage.setItem(PASSKEYS, JSON.stringify(list));
  return registerPasskeys([p]);
}

// registerPasskeys registers passkeys with every connected node and says
// how it went.
async function registerPasskeys(list) {
  if (!list.length) throw new Error("这个页面还没记下通行密钥，先创建一把");
  let ok = 0;
  const denied = [];
  const failed = [];
  for (const l of links.filter((x) => x.ready)) {
    const who = l.node.name || l.node.id;
    if (l.passkeyDenied) {
      denied.push(who); // asked once per connection: the node closes a session after three refusals
      continue;
    }
    for (const p of list) {
      try {
        await callManaged(l, "passkey.register", p);
        ok++;
      } catch (e) {
        if (e.code === "unauthorized") {
          l.passkeyDenied = true;
          denied.push(who);
        } else failed.push(`${who}（${errorText(e)}）`);
        break;
      }
    }
  }
  const notes = [];
  if (denied.length) notes.push(`${denied.join("、")} 还没允许这台设备登记通行密钥，在那台电脑上运行 tether devices grant ${state.device.id} passkey.register，然后重新打开本页`);
  if (failed.length) notes.push(`没登记上：${failed.join("、")}`);
  if (notes.length) throw new Error((ok ? `已登记 ${ok} 处；` : "") + notes.join("；"));
  return ok;
}

// pairWithPasskey pairs this page with every node the relay lists that
// trusts the passkey the user picks; it returns how many it paired.
async function pairWithPasskey(made) {
  const res = await fetch("/relay/v1/pairable", { cache: "no-store" });
  if (!res.ok) throw new Error("relay 连不上：检查网络后重试");
  const nodes = ((await res.json()).nodes || []).filter((n) => NODE_ID.test(n.id || "") && typeof n.key === "string");
  if (!nodes.length) throw new Error("现在没有电脑接受通行密钥配对：确认电脑在线、已登记过通行密钥");
  await ensureDevice(made);
  const pub = unb64(state.device.pk);
  const ts = Date.now();
  const got = await navigator.credentials.get({
    publicKey: { challenge: await passkeyChallenge(pub, ts), rpId: location.hostname, userVerification: "required", timeout: 120000 },
  });
  const r = got.response;
  const assertion = {
    c: b64url(new Uint8Array(got.rawId)),
    a: b64url(new Uint8Array(r.authenticatorData)),
    d: b64url(new Uint8Array(r.clientDataJSON)),
    s: b64url(new Uint8Array(r.signature)),
    t: ts,
  };
  const proof = "pk1." + b64url(new TextEncoder().encode(JSON.stringify(assertion)));
  let paired = 0;
  for (const n of nodes) {
    let name;
    try {
      name = await relayPairing(n.id, unb64(n.key), async () => proof);
    } catch {
      continue; // refused (a node that does not trust this passkey), offline or busy
    }
    for (const l of links.filter((x) => x.node.id === n.id)) dropLink(l);
    store.addNode(state, { id: n.id, pub: n.key, name: name || "", url: location.origin, via: "relay" });
    paired++;
  }
  save();
  startLinks();
  if (!paired) throw new Error("没有电脑认这把通行密钥。在已配对的设备上把它登记到电脑，或用配对链接");
  return paired;
}

function passkeySection() {
  const note = el("p", { class: "hint", id: "passkey-note" }, "登记一把通行密钥（存在 iCloud 钥匙串或 1Password）后，新浏览器或丢了密钥的这台设备，在配对页点「用通行密钥配对」、过一次面容就能配上所有登记过的电脑。");
  const known = knownPasskeys();
  const row = el(
    "div",
    { class: "row" },
    el("button", { class: "btn", type: "button", onclick: (e) => busy(e.currentTarget, async () => { const n = await createPasskey("tether"); note.textContent = `已创建并登记到 ${n} 台电脑。`; }) }, "创建通行密钥"),
  );
  if (known.length) {
    row.append(el("button", { class: "btn", type: "button", onclick: (e) => busy(e.currentTarget, async () => { const n = await registerPasskeys(knownPasskeys()); note.textContent = `已登记到 ${n} 台电脑（登记过的不会重复）。`; }) }, "登记到所有电脑"));
  }
  return el("section", { id: "tools-passkey" }, el("h2", {}, "通行密钥"), note, row);
}

// --- the connection to one node ----------------------------------------------

// Link is the page's connection to one node: over /ws for the node that
// served the page, through the relay otherwise. Each keeps its own
// subscriptions, approval cards and titles; links of nodes not shown stay
// connected so their cards arrive.
class Link {
  constructor(node, opt = {}) {
    this.node = node; // its record in state.nodes
    this.guest = opt.guest || null; // {device, sign, share} for a share guest; not in the roster
    this.pending = new Map();
    this.seq = 0;
    this.watching = new Set();
    this.attention = new Map(); // card key -> {conversation, data, at, version}
    this.handledCards = []; // session-only receipts, never the command, answer or transcript
    this.confirmHistory = [];
    this.dismissedAttention = new Set(); // attentionDismissKey: × / 隐藏后不再因回放送上来
    this.settledAttention = new Set(); // card ids answered anywhere: a replayed notify does not bring them back
    this.toastedInterrupt = new Set(); // auto toast keys already shown this connection
    this.confirms = new Map(); // pending confirmation request id -> its confirm.list row
    this.notices = new Map(); // notice id -> its notice.list row
    this.titles = new Map();
    this.prefetched = new Map(); // convKey -> updated_at its last page was fetched ahead at
    this.noPrefetch = new Set(); // hosts whose conversations the node said this device may not read
    this.updated = new Map(); // convKey -> updated_at as the last list gave it
    this.denied = new Set(); // "<code>:<action>" the node refused or does not know on this connection (hosts.js)
    this.models = new Map(); // convKey ("<host>/" for a new conversation) -> {at, list} of the last model list read
    this.cursor = null; // the last cursor.status
    this.cursorAt = 0; // when it was read (ms)
    this.statusError = null; // why the last cursor.status on this connection failed
    this.statusAsked = 0; // cursor.status calls sent, and the last whose answer was shown
    this.statusShown = 0;
    this.hosts = null; // the node's own counts of each host's conversations (cursor.status, hosts.changed); null: not given
    this.hostsHeard = 0; // hosts.changed events heard: a cursor.status sent before one came is older than it
    this.ready = false;
    this.stopped = false;
    this.closed = false;
    this.state = "connecting";
    this.why = null;
    this.backoff = 1000;
    this.busyUntil = 0;
    this.timer = 0;
    this.conn = null;
    // What the page shows of the link, and how it finds out (conn.js).
    this.attempting = false; // a connection attempt is under way
    this.attemptAt = 0; // when it began (ms)
    this.attemptTimer = 0;
    this.fails = 0; // attempts that failed in a row since the link was last online
    this.lostAt = Date.now(); // when that run began: the link's start, the loss, or the last "try now"
    this.everOnline = false;
    this.lastOnline = 0; // when the link was last known to be online (ms): the last thing heard before it was lost
    this.heard = 0; // when anything last arrived from the node (ms)
    this.frames = 0; // how many frames did
    this.probe = null; // a question the node has not answered yet (conn.watch)
    this.probedAt = 0;
    this.tryTimer = 0; // paints the status again when the trying period runs out
    this.listAt = new Map(); // host -> when its list was last in step with the node (ms)
    this.listed = ""; // the host whose list this connection read last
    this.pushCfg = null; // the last push.config: enabled, public key, whether this device is subscribed
    this.pushTask = null; // serialize subscription and preference changes on this link
    // A computer the account roster named, other than the one on screen,
    // waits until wakePoolComputers starts it, so a long roster does not
    // open every socket at once.
    this.held = opt.hold === true && !this.guest;
    if (this.held) this.state = "dropped";
    else this.connect();
  }

  deviceOf() {
    return this.guest?.device || state.device;
  }

  signOf() {
    return this.guest?.sign || sign;
  }

  // connect opens a connection. While it is under way the link's state stays
  // what the last one ended with; attempting says that one is being made. An
  // attempt that has no hello after a while has failed: a path that swallows
  // everything would keep it waiting for minutes.
  connect() {
    if (this.closed || this.stopped || this.held || this.ready || this.attempting) return;
    clearTimeout(this.timer);
    const remaining = this.busyUntil - Date.now();
    if (remaining > 0) {
      this.timer = setTimeout(() => this.connect(), remaining);
      return;
    }
    this.attempting = true;
    this.attemptAt = Date.now();
    clearTimeout(this.attemptTimer);
    this.attemptTimer = setTimeout(() => this.giveUp(), conn.ATTEMPT_MS);
    this.conn = this.node.via === "relay" ? this.openRelay() : this.openDirect();
  }

  // abandon lets go of the connection in hand without hearing how it ends.
  abandon() {
    const c = this.conn;
    this.conn = null;
    this.attempting = false;
    clearTimeout(this.attemptTimer);
    if (c) c.close();
  }

  // giveUp ends an attempt that got nowhere; drop ends a connection that
  // went silent (conn.watch asked and nothing came back). Both end the way a
  // closed socket does: what was in flight is rejected, a reconnect follows.
  giveUp() {
    if (!this.attempting || this.ready || this.closed || this.stopped) return;
    this.abandon();
    this.lost({ state: "dropped" });
  }

  drop() {
    if (!this.ready || this.closed || this.stopped) return;
    this.abandon();
    this.lost({ state: "dropped" });
  }

  retryNow(automatic = false) {
    if (this.closed || this.stopped || this.state === "online") return;
    if (Date.now() < this.busyUntil) return;
    if (automatic && (this.held || this.state === "offline" || this.state === "busy" || this.attempting)) return;
    if (this.held) {
      this.held = false;
      this.state = "connecting";
      this.connect();
      linkShown(this);
      return;
    }
    clearTimeout(this.timer);
    if (!automatic) {
      this.backoff = 1000;
      this.fails = 0;
      this.lostAt = Date.now();
      this.state = "connecting";
    }
    if (!this.attempting || Date.now() - this.attemptAt >= conn.YOUNG_MS) {
      this.abandon();
      this.connect();
    }
    linkShown(this);
  }

  hello() {
    return { kind: "hello", versions: [VERSION], device: this.deviceOf().id, software: "tether-pwa/0" };
  }

  openDirect() {
    const ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws");
    const c = { send: (o) => ws.send(JSON.stringify(o)), close: () => ws.close() };
    ws.onopen = () => c.send(this.hello());
    ws.onmessage = (e) => {
      let f;
      try {
        f = JSON.parse(e.data);
      } catch (err) {
        return;
      }
      if (this.conn === c) this.frame(f);
    };
    ws.onclose = (e) => {
      if (this.conn !== c) return;
      this.lost(e.code === CLOSE_VERSION ? { stop: "version" } : { state: "dropped" });
    };
    return c;
  }

  openRelay() {
    const conn = fromWebSocket(new WebSocket(clientURL(this.node.id, false)));
    const c = { session: null, greeted: false, gone: false };
    c.send = (o) => c.session.send(enc.encode(JSON.stringify(o)));
    c.close = () => {
      c.gone = true;
      if (c.session) c.session.close();
      else conn.close(1000, "e2e: session ended");
    };
    const end = (err) => {
      if (this.conn === c && !c.gone) this.lost(classify(err, conn.received()));
    };
    // early: C2 is out (the node's key was checked at N1, and only the
    // pinned node can read what follows), so hello goes in the same breath,
    // and with it what prime() is about to ask for (sendAhead): N2, the
    // node's hello and the first answers come back in one round trip.
    // Those requests only read (AHEAD), and each is signed for this node
    // and this protocol version, so a node of another version refuses
    // them; what changes anything waits for the node's hello.
    const greet = (session) => {
      if (c.gone || this.conn !== c || c.greeted) return;
      c.session = session;
      c.greeted = true;
      c.send(this.hello()).catch(() => {}); // a failed write ends the connection, which connect or receive reports
      this.sendAhead(c);
    };
    (async () => {
      try {
        c.session = await connect(conn, { mode: MODE_SESSION, nodeId: this.node.id, nodeKey: unb64(this.node.pub), deviceId: this.deviceOf().id, sign: this.signOf(), early: greet });
      } catch (err) {
        end(err);
        return;
      }
      if (c.gone) {
        c.session.close();
        return;
      }
      greet(c.session);
      for (;;) {
        let p;
        try {
          p = await c.session.receive();
        } catch (err) {
          end(err);
          return;
        }
        let f;
        try {
          f = JSON.parse(dec.decode(p));
        } catch (err) {
          continue;
        }
        if (this.conn !== c || c.gone) return;
        this.frame(f);
      }
    })();
    return c;
  }

  setState(s, why) {
    this.state = s;
    this.why = why || null;
    linkChanged(this);
    metrics.state(this, s);
  }

  // lost ends the connection: what was in flight may have reached the
  // node; then either a reconnect after a backoff, or a stop. A connection
  // found gone right after the page was seen again is made again at once
  // (conn.quick): it went while the page slept.
  lost(how) {
    const was = this.ready;
    this.ready = false;
    this.attempting = false;
    if (this.conn) this.conn.over = true; // what was not sent on it yet is not sent
    clearTimeout(this.attemptTimer);
    if (this.probe) {
      clearTimeout(this.probe.timer);
      this.probe = null;
    }
    for (const p of this.pending.values()) {
      clearTimeout(p.timer);
      const err = new Error("连接断开：这个请求可能已送达电脑，稍后刷新确认结果");
      err.maybeDelivered = true;
      p.reject(err);
    }
    this.pending.clear();
    if (was) {
      // a connection ended: a run of attempts begins, and what the page shows was in step with the node until the last thing heard
      this.fails = 0;
      this.lostAt = Date.now();
      this.lastOnline = this.heard || this.lastOnline;
      wentAway(this);
    } else this.fails += 1; // an attempt failed
    if (how.stop && this.guest) {
      endGuest(true);
      this.stop({ status: "分享已结束", text: "这条分享已经撤销或过期。" });
      return;
    }
    if (how.stop === "refused" && this.node.pool && (this.poolTries || 0) < POOL_RETRY.length && !this.stopped && !this.closed) {
      // a computer the account roster named may not have taken this device in yet: it syncs when it sees the device, within a minute
      const wait = POOL_RETRY[this.poolTries || 0];
      this.poolTries = (this.poolTries || 0) + 1;
      this.setState("dropped");
      clearTimeout(this.timer);
      this.timer = setTimeout(() => this.connect(), wait);
      return;
    }
    if (how.stop) {
      this.stop(STOPPED[how.stop]);
      return;
    }
    if (this.stopped || this.closed) return;
    this.setState(how.state);
    const retry = conn.retryDelay(how.state, this.backoff, was && conn.quick(this));
    if (how.state === "busy") this.busyUntil = Date.now() + retry.wait;
    clearTimeout(this.timer);
    this.timer = setTimeout(() => this.connect(), retry.wait);
    this.backoff = retry.backoff;
  }

  // stop gives the node up until the page is reloaded or paired again:
  // nothing more is sent and there is no reconnecting.
  stop(why) {
    if (this.stopped) return;
    this.stopped = true;
    this.ready = false;
    this.attempting = false;
    clearTimeout(this.timer);
    clearTimeout(this.attemptTimer);
    this.setState("stopped", why);
    if (this.conn) this.conn.close();
    if (this.node.pool === true) wakePoolComputers();
  }

  // close ends the link for good, quietly (the node was forgotten).
  close() {
    this.closed = true;
    this.ready = false;
    this.attempting = false;
    clearTimeout(this.timer);
    clearTimeout(this.attemptTimer);
    clearTimeout(this.tryTimer);
    if (this.conn) this.conn.close();
  }

  frame(f) {
    if (this.stopped || this.closed) return;
    this.heard = Date.now();
    this.frames += 1;
    if (f.kind === "hello") {
      if (!Array.isArray(f.versions) || !f.versions.includes(VERSION) || !NODE_ID.test(f.node || "")) {
        this.stop(STOPPED.version);
        return;
      }
      const pinned = this.node.id;
      if (pinned && pinned !== f.node) {
        this.stop(STOPPED.node);
        return;
      }
      if (!pinned) {
        store.pinDirect(state, f.node); // paired before nodes named themselves
        save();
      }
      this.ready = true;
      this.backoff = 1000;
      this.busyUntil = 0;
      clearTimeout(this.timer);
      this.statusError = null;
      this.attempting = false;
      clearTimeout(this.attemptTimer);
      this.fails = 0;
      this.everOnline = true;
      this.lastOnline = this.heard;
      this.setState("online");
      this.prime();
      return;
    }
    if (f.kind === "res") {
      const p = this.pending.get(f.id);
      if (!p) return;
      this.pending.delete(f.id);
      clearTimeout(p.timer);
      if (f.ok) p.resolve(f.result);
      else {
        // The message stays the node's own words: send and model checks match
        // those. What a person reads is errorText, from the same raw text.
        const proto = f.error || {};
        const raw = typeof proto.message === "string" ? proto.message : "";
        const err = new Error(raw);
        err.code = proto.code || "";
        err.raw = raw;
        err.node = true;
        p.reject(err);
      }
      return;
    }
    if (f.kind === "event") onEvent(this, f);
  }

  // call asks the node for an action. One that went out with the hello
  // (sendAhead) is not sent twice: its first asker on this connection gets
  // that request's answer.
  async call(action, args) {
    if (!this.ready || !this.signOf()) throw new Error(conn.NOT_CONNECTED);
    const ahead = this.conn?.ahead;
    if (ahead) {
      const key = aheadKey(action, args);
      const sent = ahead.get(key);
      if (sent) {
        ahead.delete(key);
        return sent;
      }
    }
    return this.request(this.conn, action, args, false);
  }

  // firstAsks is what prime() will ask for as things stand: the same
  // actions with the same arguments. A guess that turns out wrong (the
  // person went elsewhere meanwhile) costs one request nobody reads.
  firstAsks() {
    if (this.guest) return [["share.subscribe", {}], ["share.info", {}], ["share.read", { limit: 40 }]];
    const asks = [["conversation.subscribe", {}]];
    for (const id of this.watching) asks.push(["conversation.subscribe", { id, on: true }]);
    if (this !== cur()) return asks;
    asks.push([HOSTS.cursor.actions.status, {}]);
    if (current && current.link === this && !current.missing) {
      const read = hostOf(current.host).actions.read;
      if (!current.loaded) {
        // the same arguments loadThread sends, seen included, so the read that
        // went out with the hello is the one it awaits
        const readArgs = { id: current.id, limit: 40 };
        if (current.host === "cursor" && !current.seenSent) readArgs.seen = true;
        asks.push(["conversation.subscribe", { id: current.id, on: true }], [read, readArgs]);
      }
      else if (!current.pulling) asks.push([read, { id: current.id, after_rowid: current.lastRow, limit: 100 }]);
    }
    if (route().name === "list" || nav.listView()) {
      const hosts = listHost === "active" ? HOST_IDS : [listHost];
      for (const h of hosts) asks.push([hostOf(h).actions.list, { limit: 50 }]);
    }
    return asks;
  }

  // sendAhead sends them on c, right behind the hello, and keeps each
  // under its key for call() to hand out once the node's hello is in.
  sendAhead(c) {
    c.ahead = new Map();
    if (!this.signOf()) return;
    let asks = [];
    try {
      asks = this.firstAsks();
    } catch {
      return; // the page is not far enough to say: prime() asks
    }
    for (const [action, args] of asks) {
      const key = aheadKey(action, args);
      if (!AHEAD.has(action) || c.ahead.has(key)) continue;
      const sent = this.request(c, action, args, true);
      sent.catch(() => {}); // nobody may come for it
      c.ahead.set(key, sent);
    }
  }

  async request(via, action, args, early) {
    this.seq += 1;
    const req = {
      kind: "req",
      v: VERSION,
      node: this.node.id,
      id: `w${this.seq}-${Date.now().toString(36)}`,
      ts: Date.now(),
      nonce: newNonce(),
      device: this.deviceOf().id,
      action,
      args: args || {},
    };
    req.sig = await signRequestWith(req, this.signOf());
    const live = () => this.conn === via && !via.over && !this.stopped && !this.closed && (early || this.ready);
    if (!live()) throw new Error(conn.NOT_SENT);
    return new Promise((resolve, reject) => {
      let dispatched = false;
      const timer = setTimeout(() => {
        this.pending.delete(req.id);
        const error = new Error(dispatched ? "node 没有及时回应" : conn.NOT_SENT);
        error.maybeDelivered = dispatched;
        reject(error);
      }, CALL_TIMEOUT);
      this.pending.set(req.id, { resolve, reject, timer });
      Promise.resolve()
        .then(() => {
          if (!live()) return;
          dispatched = true;
          return via.send(req);
        })
        .catch(() => {}); // a lost connection rejects it in lost()
    });
  }

  // prime sends, after every hello of the node, everything a connection
  // starts with: the event subscriptions, and for the node on show its
  // status, the list, and the open conversation (what it missed while the
  // connection was down, by after_rowid, or its page when it never
  // loaded). All of it goes out at once, so the page has its data one
  // round trip after hello.
  prime() {
    // a new connection is a new session for the node's count of refusals, and what was refused may have been granted since
    this.denied.clear();
    this.noPrefetch.clear();
    this.models.clear();
    const c = this.conn;
    if (this.guest) {
      const share = this.guest.share;
      const subs = [this.call("share.subscribe", {}), this.call("share.info", {}), this.call("share.read", { limit: 40 })];
      Promise.all(subs).then(([, info, page]) => {
        if (guestSession && guestSession.share === share) applyGuestPage(info, page);
      }).catch((e) => {
        if (e && e.code === "unauthorized") endGuest(true);
      });
      if (c) c.ahead = null;
      return;
    }
    const subs = [this.call("conversation.subscribe", {})];
    for (const id of this.watching) subs.push(this.call("conversation.subscribe", { id, on: true }));
    this.confirmsPrimed = false;
    this.noticesPrimed = false;
    this.pushCfg = null;
    this.pushTask = null;
    this.poolTries = 0;
    renderAttention(); // what this computer already holds, before its list comes back
    if (!pendingLink && route().name !== "pair") {
      primeConfirms(this); // not in the middle of pairing another computer
      primeNotices(this);
      void syncPush(this);
      const r = route();
      if (r.name === "confirm" && this !== cur() && confirmLink(r) === this) renderConfirm(r);
      if (r.name === "notice" && noticeLink(r) === this && noticeRead !== r.id) renderNotice(r);
    }
    if (origin === "relay" && this.node.via === "relay") discoverPool(this);
    if (this === cur()) {
      refreshStatus();
      if (current && current.link === this && !current.missing) {
        void current.picker?.refresh();
        if (current.loaded) {
          // back after a gap: what the view claimed "now" before it is not known to hold any more. Cursor's
          // live line goes unless an event of now shows it again (staleHook); the queue is read again; the
          // thread catches up by its last row
          current.gapAt = Date.now();
          current.showManaged?.("");
          if (current.host === "cursor") tailDo(current, (tail) => tail.hook({ type: "stop" }, false));
          if (hostOf(current.host).queue) loadQueue(current);
          pullNew(current);
        } else loadThread(current);
      }
      if (cachedList(this, "codex").length) this.pendingReceipts = Symbol();
      if (route().name === "list" || nav.listView()) listAgain(this);
      if (route().name === "tools") pluginPanel?.reconnect();
      refreshShares(this).then(() => {
        if (this === cur()) paintListShares(this);
        paintShareMark();
      });
      document.querySelector('.new-chat-form')?.dispatchEvent(new Event('tether-ready'));
      document.getElementById('model-dialog')?.dispatchEvent(new Event('tether-ready'));
    }
    Promise.all(subs).catch((e) => {
      if (this === cur() && this.conn === c && !conn.notConnected(e)) toast(errorText(e), "error");
    });
    if (c) c.ahead = null; // whatever went ahead and was not asked for just now is nobody's
  }

  watch(id) {
    this.watching.add(id);
    return this.ready ? this.call("conversation.subscribe", { id, on: true }) : Promise.resolve();
  }

  unwatch(id) {
    this.watching.delete(id);
    if (this.ready) this.call("conversation.subscribe", { id, on: false }).catch(() => {});
  }
}

const links = [];

// cur is the link of the node the page shows.
function cur() {
  const n = store.currentNode(state);
  return (n && links.find((l) => l.node === n)) || null;
}

// POOL_RETRY is how long a computer added from the account roster is tried
// again after refusing this device, before the page gives it up like any
// other refusal.
const POOL_RETRY = [3000, 10000, 30000, 60000];

// discoverPool asks a node, once a connection, for the computers of the
// account roster this device belongs to, and adds the ones this page does
// not have: each pinned to the key the roster carries, which has to be the
// key of its id. A node that does not know the action, or a device not in
// the roster, adds nothing.
async function discoverPool(link) {
  let answer;
  try {
    answer = await guardedCall(link, "account.computers", {}, false);
  } catch {
    return;
  }
  if (!answer || !answer.shared || !Array.isArray(answer.computers) || !state) return;
  const found = [];
  for (const c of answer.computers) {
    if (!c || typeof c.id !== "string" || typeof c.key !== "string" || c.self) continue;
    try {
      if (nodeIdOf(unb64(c.key)) !== c.id) continue;
    } catch {
      continue;
    }
    found.push({ id: c.id, key: c.key, name: typeof c.name === "string" ? c.name : "", relay: c.relay });
  }
  const added = store.addPoolNodes(state, found, location.hostname, location.origin);
  if (!added.length) return;
  save();
  startLinks();
  renderNodeSwitch();
  const via = link.node.name || "这台电脑";
  toast(`经 ${via} 加入了 ${added.map((n) => n.name || n.id.slice(0, 12)).join("、")}`);
}

// POOL_WAKE_MAX is how many computers a page connects to on its own. The
// one on screen always connects; account computers beyond the rest of the
// cap wait until one of these stops.
const POOL_WAKE_MAX = 8;

function wakePoolComputers() {
  let live = 0;
  for (const l of links) {
    if (!l.guest && !l.held && !l.stopped && !l.closed) live++;
  }
  for (const l of links) {
    if (live >= POOL_WAKE_MAX) return;
    if (!l.held || l.guest || l.stopped || l.closed) continue;
    l.held = false;
    l.state = "connecting";
    l.connect();
    live++;
  }
}

function startLinks() {
  if (!state || !sign) return;
  for (const n of state.nodes) {
    if (origin === "relay" ? n.via !== "relay" : n.via !== "direct") continue;
    if (!links.some((l) => l.node === n)) {
      const hold = n.pool === true && n.id !== state.current;
      links.push(new Link(n, { hold }));
    }
  }
  wakePoolComputers();
}

// A page that comes back into view may have been granted what it was refused (the
// person went to the computer to do it): it asks again, once.
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState !== "visible") return;
  paintPushGaps();
  for (const l of links) {
    l.denied.clear();
    l.noPrefetch.clear();
  }
});

function dropLink(l) {
  if (!l.guest && state?.device) localStorage.removeItem(pushReceiptKey(l));
  l.close();
  links.splice(links.indexOf(l), 1);
  if (!l.guest) paintNotices();
}

function linkChanged(l) {
  linkShown(l);
  if (l.pushCfg) paintPushGaps();
  if (l === cur() && l.state === "stopped" && l.why) toast(l.why.text, "error");
}

// linkShown paints what a link's state means for the page: the status line
// when it is the node on show, and the node switch. What a link shows also
// changes with time (a link that keeps failing stops saying it is
// connecting), so while that is still to come it is painted again then.
function linkShown(l) {
  if (l === cur()) {
    showStatus();
    toolsStatus(l);
  }
  renderNodeSwitch();
  clearTimeout(l.tryTimer);
  const left = l.lostAt + conn.TRY_MS - Date.now();
  if (!l.closed && !l.stopped && l.state !== "online" && left > 0) l.tryTimer = setTimeout(() => linkShown(l), left + 30);
}

// displayOf is what a link shows now (conn.display).
function displayOf(l) {
  return conn.display(l, { now: Date.now(), onLine: conn.netUp(l, navigator.onLine) });
}

// stampShownList moves the freshness of the list on show to at. The active
// filter keeps each host's own list in step; a host this view never loaded
// has no time to move. "active" is not a cache section.
function stampShownList(link, at) {
  if (!link?.node?.id || link.listed !== listHost) return;
  if (listHost === "active") {
    link.listAt.set("active", at);
    for (const h of HOST_IDS) {
      if (!link.listAt.get(h)) continue;
      link.listAt.set(h, at);
      store.touchList(localStorage, link.node.id, at, h);
    }
    return;
  }
  link.listAt.set(listHost, at);
  store.touchList(localStorage, link.node.id, at, listHost);
}

// wentAway notes, at the moment a link is lost, how fresh what the page
// shows of its node is: the open conversation and the list on show were kept
// in step with the node until the last thing heard from it.
function wentAway(link) {
  const at = link.heard;
  if (!at) return;
  if (current && current.link === link && current.loaded) {
    current.syncedAt = Math.max(current.syncedAt || 0, at);
    keepThread(current, true);
  }
  if (link === cur() && route().name === "list") stampShownList(link, at);
  link.listed = "";
}

// stillInStep notes, when the page is hidden or goes away while its node is
// online, that the open conversation and the list on show were in step with
// the node until now: a page that opens later without the node says so.
function stillInStep() {
  const l = cur();
  if (!l || !l.ready) return;
  const now = Date.now();
  if (current && current.link === l && current.loaded) {
    current.syncedAt = now;
    keepThread(current, true);
  }
  if (route().name === "list") stampShownList(l, now);
}
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "hidden") stillInStep();
});
window.addEventListener("pagehide", stillInStep);
// what a view still has to write (a draft, the open thread) is written when the page moves on to another view
window.addEventListener("hashchange", () => conn.flush());

// contentAt is when what the page shows of a node was last in step with it
// (ms), 0 when that is not known: the open conversation's time, the list's,
// and on the other pages when the link was last online.
function contentAt(l) {
  const r = route();
  if (r.name === "conversation") return current && current.link === l ? current.syncedAt || 0 : 0;
  if (r.name === "list") return listTime(l, listHost);
  return l.lastOnline;
}

// listTime is when a host's list was last in step with the node (ms, 0 when
// not known): what this page read, else what the cache says of an earlier one.
function listTime(l, host) {
  if (host === "active") {
    if (!l.listAt.has("active")) {
      const times = HOST_IDS.map((h) => listTime(l, h));
      l.listAt.set("active", times.every((t) => t > 0) ? Math.min(...times) : 0);
    }
    return l.listAt.get("active");
  }
  if (!l.listAt.has(host)) l.listAt.set(host, l.node.id ? store.listAtOf(localStorage, l.node.id, host) : 0);
  return l.listAt.get(host);
}

// keepThread writes the open conversation to the cache as it stands: the
// bubbles on show (what arrived while it was watched included), whether its
// turn runs, its queue, and when it was last in step with the node. It is
// written a second after the last change, at once when now is set, and when
// the page goes away (conn.flush). A view that was never read from the node
// has nothing to add to what the cache holds.
function keepThread(state, now = false) {
  if (!state.kept || !state.link.node.id) return;
  const key = convKey(state.host, state.id);
  conn.later("thread:" + key, now ? 0 : 1000, () => {
    const link = state.link;
    if (!link.node.id || !links.includes(link)) return; // the node was forgotten meanwhile
    const receipts = state.echoes.map(echo => ({ text: echo.text, after: echo.after, status: echo.queued ? "queued" : echo.node.dataset.sendState, queueId: echo.queueId, nativeQueue: echo.nativeQueue }));
    store.putThread(localStorage, link.node.id, state.id, { title: link.titles.get(key) || "", bubbles: state.kept, lastRow: state.lastRow, nextBefore: state.keptBefore, updatedAt: link.updated.get(key) || state.cachedAt, generating: state.generating || !!state.tail?.working, queue: state.queue, receipts, syncedAt: state.syncedAt, related: state.related, source: state.source || "" }, state.host);
  });
  if (now) conn.flush();
}

// keptBubbles takes what a read brought into what the cache will keep of
// the view: the newest store.MAX_BUBBLES, and where older ones start (the
// row of the first one kept, once any were let go).
function keptBubbles(state, bubbles, before) {
  if (before !== undefined) {
    state.kept = bubbles.slice();
    state.keptBefore = before;
  } else state.kept.push(...bubbles);
  if (state.kept.length > store.MAX_BUBBLES) {
    state.kept = state.kept.slice(-store.MAX_BUBBLES);
    if (state.kept[0].rowid) state.keptBefore = state.kept[0].rowid;
  }
}

// --- load report -----------------------------------------------------------

// One report per page load (client.metrics; numbers and fixed words only):
// what the iOS shell marked before the page ran (data-tether-shell on
// <html>: the process start, its view and the load call, as epoch ms), the
// navigation, and when this page first showed a list or a conversation,
// was online and had the fresh list, and when a blank stack was put back
// (why: blank | history | bfcache), in ms from its start. A previous
// document that ended without pagehide (the WebContent process was killed)
// is prev:killed plus prev_vis / prev_gap / prev_age, never a URL or
// content. A page that comes back to the front and finds its node gone,
// or loses it within a few seconds, reports the reconnect the same way
// (kind resume, counted from the moment it came back, with how long it
// was hidden). Sent once, after the fresh list or 15 s after online; a
// refusal is not retried, and an unauthorized (a device paired before
// this action existed) stops further reports so three of them do not
// close the session.
const RESUME_WINDOW = 10000;
const HB_KEY = "tether.hb.v1";
const HB_MS = 15000;
function clampMark(n) {
  n = Math.round(Number(n) || 0);
  if (n < 0) return 0;
  if (n > 86400000) return 86400000;
  return n;
}
function hbRead() {
  try { return JSON.parse(localStorage.getItem(HB_KEY) || "null"); } catch { return null; }
}
function hbWrite(row) {
  try { localStorage.setItem(HB_KEY, JSON.stringify(row)); } catch { /* private mode */ }
}
function takePrevKill() {
  const prev = hbRead();
  const now = Date.now();
  const vis = document.visibilityState === "hidden" ? "h" : "v";
  hbWrite({ at: now, vis, born: now, visAt: now });
  if (!prev || prev.ok === 1) return null;
  if (typeof prev.at !== "number" || typeof prev.born !== "number") return null;
  return {
    prev: "killed",
    prev_vis: prev.vis === "h" ? "h" : "v",
    prev_gap: clampMark(now - prev.at),
    prev_age: clampMark(prev.at - prev.born),
  };
}
let diagnostics = window.tetherDiagnostics;
let bootState = "app";
const hbPrev = takePrevKill();
function connectDiagnostics() {
  diagnostics = window.tetherDiagnostics;
  diagnostics?.record("app");
  if (hbPrev) diagnostics?.record("unclean");
  if (bootState === "ready") diagnostics?.ready();
  if (bootState === "boot-failed") diagnostics?.record("boot-failed");
}
if (diagnostics) connectDiagnostics();
else document.addEventListener("tether-diagnostics-ready", connectDiagnostics, { once: true });
// a document that has ended stays ended: an unloading page fires
// visibilitychange after pagehide, and that beat must not take the mark off.
let hbEnded = false;
function hbBeat(end) {
  if (end) hbEnded = true;
  const now = Date.now();
  const vis = document.visibilityState === "hidden" ? "h" : "v";
  const cur = hbRead() || {};
  const visAt = cur.vis === vis ? (Number(cur.visAt) || now) : now;
  const row = { at: now, vis, born: Number(cur.born) || now, visAt, since: now - visAt };
  if (hbEnded) row.ok = 1;
  hbWrite(row);
}
setInterval(() => { if (document.visibilityState === "visible") hbBeat(); }, HB_MS);
document.addEventListener("visibilitychange", () => hbBeat());
window.addEventListener("pagehide", () => hbBeat(true));
window.addEventListener("pageshow", (e) => { if (e.persisted) { hbEnded = false; hbBeat(); } });
const metrics = {
  marks: {},
  base: 0, // what the marks count from: the page's start, or the moment it came back
  kind: "open",
  hidden: null,
  hiddenAt: 0,
  backAt: 0, // when the page last came back to the front
  sent: false,
  denied: false, // the node refused client.metrics: do not send again
  timer: 0,
  why: "", // blank | history | bfcache, when the stack was put back
  mark(name) {
    if (this.sent || name in this.marks) return;
    this.marks[name] = Math.round(performance.now() - this.base);
    if (name === "online") this.timer = setTimeout(() => this.send(), 15000);
    if (name === "list" && "online" in this.marks) this.send();
  },
  recover(why) {
    diagnostics?.record(why);
    if (this.sent) return;
    if (!this.why && (why === "blank" || why === "history" || why === "bfcache")) this.why = why;
    this.mark("recover");
  },
  // state: the link of link's node changed to s
  state(link, s) {
    if (link !== cur()) return;
    if (s === "online") {
      diagnostics?.record("online");
      this.mark("online");
      if (this.sent && diagnostics?.pending().length) this.sendFault();
    } else {
      if (s !== "connecting") diagnostics?.record("offline");
      if (this.sent && this.backAt && performance.now() - this.backAt < RESUME_WINDOW) this.resume();
    }
  },
  visibility() {
    if (document.visibilityState === "hidden") {
      this.hiddenAt = performance.now();
      return;
    }
    this.backAt = performance.now();
    const link = cur();
    const pending = !this.sent && this.kind === "resume" && !("online" in this.marks); // the last resume never reconnected: count from now
    if ((this.sent || pending) && link && link.state !== "online") this.resume();
  },
  // resume starts a reconnect measurement from the moment the page came back
  resume() {
    if (!this.hiddenAt) return;
    this.kind = "resume";
    this.hidden = Math.round(this.backAt - this.hiddenAt);
    this.base = this.backAt;
    this.marks = {};
    this.why = "";
    this.sent = false;
    clearTimeout(this.timer);
  },
  shell() {
    let raw;
    try {
      raw = JSON.parse(document.documentElement.dataset.tetherShell || "null");
    } catch (e) {
      return undefined;
    }
    if (!raw || typeof raw !== "object") return undefined;
    const rel = (v) => (Number.isFinite(v) ? Math.round(v - performance.timeOrigin) : undefined);
    const count = (v) => (Number.isInteger(v) && v >= 0 ? v : 0);
    return { process: rel(raw.process), view: rel(raw.view), load: rel(raw.load), loads: count(raw.loads), terminated: count(raw.terminated), reason: typeof raw.reason === "string" ? raw.reason : undefined };
  },
  nav() {
    const e = performance.getEntriesByType("navigation")[0];
    if (!e) return undefined;
    return { type: e.type, sw: e.workerStart > 0, ttfb: Math.round(e.responseStart), dom: Math.round(e.domContentLoadedEventEnd) };
  },
  send() {
    if (this.sent || this.denied) return;
    const link = cur();
    if (!link || !link.ready) return;
    this.sent = true;
    clearTimeout(this.timer);
    const report = { kind: this.kind, t: this.marks };
    if (this.why) report.why = this.why;
    if (this.kind === "open") {
      report.nav = this.nav();
      // the shell's marks belong to the navigation it asked for, not to a reload of it
      if (!report.nav || report.nav.type === "navigate") report.shell = this.shell();
      if (hbPrev) {
        report.prev = hbPrev.prev;
        report.prev_vis = hbPrev.prev_vis;
        report.prev_gap = hbPrev.prev_gap;
        report.prev_age = hbPrev.prev_age;
      }
    } else report.hidden = this.hidden;
    this.submit(link, report);
  },
  submit(link, report) {
    const batch = diagnostics?.pending();
    if (batch?.length) report.diagnostics = batch;
    link.call("client.metrics", report).then(result => {
      if (!result?.diagnostics) return;
      diagnostics?.acknowledge(batch);
      if (cur() !== link || this.denied) return;
      this.diagnosticLink = link;
      if (diagnostics?.pending().length) this.sendFault();
    }).catch(error => {
      if (error?.code === "unauthorized") this.denied = true;
      else console.warn("[PWA] metrics unavailable");
    });
  },
  sendFault() {
    const link = this.diagnosticLink;
    if (!link || this.denied || link !== cur()) return;
    conn.later("pwa-fault", 1500, () => {
      if (cur() === link && link.ready && !this.denied && diagnostics?.pending().length) this.submit(link, { kind: "diagnostic" });
    });
  },
};
document.addEventListener("tether-fault", () => metrics.sendFault());
document.addEventListener("tether-diagnostics-ready", () => metrics.sendFault(), { once: true });

// --- status bar ------------------------------------------------------------

// showStatus paints the header's status line for the node on show: its
// mark, the words for its state, when what is on screen is from and 重试
// while it is offline; <html data-conn>, the strip under the header and the
// rest of what claims "now" follow (conn.paint). p#status keeps the
// data-state it always had: online, offline, or "" while connecting.
function showStatus() {
  const l = cur();
  if (!l) {
    conn.paint(originDown ? { state: "offline", legacy: "offline", text: ORIGIN_DOWN } : { state: "none", text: state ? "" : "未配对" });
    return;
  }
  const d = displayOf(l);
  const view = {
    state: d.state,
    legacy: d.state === "online" ? "online" : d.state === "offline" ? "offline" : "",
    text: conn.label(l, d),
    // something of the node is on screen: it was online in this page's life, or its cache is painted
    content: l.everOnline || !!document.querySelector("#conv-list a.conv, #thread .bubble"),
  };
  if (d.state === "online") {
    if (l.statusError) {
      view.note = " · Cursor 状态没读到";
      view.title = "读取 Cursor 状态失败：" + errorText(l.statusError);
      const raw = errorRawMuted(l.statusError);
      if (raw) view.title += " " + raw;
    } else {
      const st = l.cursor;
      const parts = st ? [st.running ? "Cursor 运行中" : "Cursor 未运行", st.bridge_connected ? "旁路已连" : "旁路未连"] : ["已连接"];
      if (st && st.generating) parts.push("生成中");
      view.title = parts.join(" · ");
    }
  } else if (d.state === "offline" && d.why !== "stopped") {
    view.asOf = conn.asOf(d, contentAt(l));
    view.retry = true;
  }
  conn.paint(view);
}

// refreshStatus reads the shown node's Cursor status. A read that fails on a
// connection that stays up leaves the bar connected, with a note that the
// status was not read, until a read works (the 30-second poll tries again).
// An answer to a call older than one already shown is dropped. It goes
// through the guard like the page's other own requests, so a node that
// refuses it is asked once per connection; manual is a person's tap, which
// always asks.
async function refreshStatus(manual = false) {
  const l = cur();
  if (!l || !l.ready) return;
  const asked = ++l.statusAsked;
  const heard = l.hostsHeard;
  const policies = l.policyHeard || 0;
  const prevManual = l.cursor && l.cursor.composer_queue ? l.cursor.composer_queue.manual : "";
  let st = null;
  let err = null;
  try {
    st = await callGuarded(l, hostOf("cursor").actions.status, {}, state.device.id, { manual: manual === true });
  } catch (e) {
    err = e;
  }
  if (asked < l.statusShown || (err && !l.ready)) return; // a lost connection: the bar says so
  l.statusShown = asked;
  if (err) l.statusError = err;
  else {
    l.cursor = st;
    l.cursorAt = Date.now();
    l.statusError = null;
    // a policy.changed heard while this was asked is newer than its switch
    if ((l.policyHeard || 0) === policies && st && st.auto_resume) l.policy = st.auto_resume;
    else if (l.policy && st) st.auto_resume = l.policy;
    if ((l.policyHeard || 0) === policies && st && st.subagent_variants) l.subagents = st.subagent_variants;
    else if (l.subagents && st) st.subagent_variants = l.subagents;
    takeHosts(l, st, heard);
    keepStatus(l);
    if (current && current.link === l) {
      current.syncPics?.();
      if (current.managedTurn) current.showManaged?.(current.managedTurn);
      current.slot?.();
    }
  }
  if (l === cur()) {
    showStatus();
    toolsStatus(l);
    if (route().name === "tools") renderDevices();
    const manual = l.cursor && l.cursor.composer_queue ? l.cursor.composer_queue.manual : "";
    const stopGrant = deviceGrant("cursor.conversation.interrupt");
    const respondGrant = deviceGrant("cursor.interaction.respond");
    const grantsMoved = stopGrant !== l.stopGrant || respondGrant !== l.respondGrant;
    l.stopGrant = stopGrant;
    l.respondGrant = respondGrant;
    if ((manual !== prevManual || grantsMoved) && current && current.link === l && current.queue && $("queue")) {
      renderQueue(current, {
        items: (current.queue.items || []).map((it) => ({ item_id: it.id, preview: it.preview, model: it.model })),
        cursor_items: current.queue.cursor,
      }, current.queue.count);
    }
    if (grantsMoved && current && current.link === l) renderMolten(current);
  }
}

// keepStatus keeps a node's cursor.status for a page that opens while the
// node is away: when what the page shows of it changed, and every few
// minutes for its time.
function keepStatus(l) {
  if (!l.node.id || !l.cursor) return;
  const a = l.cursor.adapter || {};
  const molten = l.cursor.molten && typeof l.cursor.molten === "object" ? l.cursor.molten : null;
  const sig = JSON.stringify([!!l.cursor.running, !!l.cursor.bridge_connected, !!l.cursor.generating, l.cursor.version || "", a.version || "", !!a.patched, !!a.verified, l.hosts, !!(molten && molten.control === true), molten && typeof molten.reason === "string" ? molten.reason : ""]);
  if (l.statusKept && l.statusKept.sig === sig && l.cursorAt - l.statusKept.at < 120000) return;
  l.statusKept = { sig, at: l.cursorAt };
  store.putStatus(localStorage, l.node.id, { ...l.cursor, hosts: l.hosts }, l.cursorAt);
}

// noteMoltenControl stores the control plane from a cursor.surface event,
// or from a cursor.status read while the link was quiet, and shows it on
// the stop button and the tools page.
function noteMoltenControl(link, molten) {
  if (!link || !molten || typeof molten !== "object") return;
  link.cursor = link.cursor || {};
  const next = { control: molten.control === true };
  const reason = typeof molten.reason === "string" ? molten.reason : "";
  if (reason) next.reason = reason;
  link.cursor.molten = next;
  link.cursorAt = Date.now();
  keepStatus(link);
  if (current && current.link === link) current.slot?.();
  if (link === cur()) toolsStatus(link);
}

// knownStatus is the cursor.status to show for a link: the one read on this
// page, else the one kept by an earlier page; at is when it was read.
function knownStatus(l) {
  if (l.cursor) return { status: l.cursor, at: l.cursorAt };
  if (l.keptStatus === undefined) l.keptStatus = (l.node.id && store.statusOf(localStorage, l.node.id)) || null;
  return { status: l.keptStatus, at: l.keptStatus ? l.keptStatus.at : 0 };
}

// takeHosts takes, for the link they came from, the node's counts of each
// host's conversations that work and that wait for an answer: the hosts of a
// cursor.status (read: how many hosts.changed had been heard when it was
// asked) or of a hosts.changed. A status that such an event overtook is
// older than the event and is not taken; a status without hosts is an older
// node's, whose marks come from the lists this page loaded. The counts are
// kept with the cached status and painted on the host tabs.
function takeHosts(l, from, read) {
  const hosts = store.hostsOf(from?.hosts);
  if (read === undefined) {
    if (!hosts) return;
    l.hostsHeard += 1;
  } else if (read !== l.hostsHeard) return;
  l.hosts = hosts;
  keepStatus(l);
  if (l === cur()) paintHostMarks(l);
}

// toolsStatus paints the tools page's Cursor status, when that page is on
// show: what is known of it, marked with its time while the node is away.
function toolsStatus(l) {
  const out = document.querySelector(".cursor-summary");
  if (!out || !l) return;
  paintExecution(l);
  if (statusHost === "cursor") {
    const known = knownStatus(l);
    paintCursorSummary(out, known.status, l.statusError, l.ready ? 0 : known.at);
  }
  paintAutoResume(l);
  paintSubagents(l);
  paintPatchFeatures(l);
}

// --- choosing the node -------------------------------------------------------

function renderNodeSwitch() {
  const btn = $("node-switch");
  const show = origin === "relay" && !!state && state.nodes.length > 0;
  btn.hidden = !show;
  if (!show) {
    uiCloseNodeMenu(true);
    return;
  }
  const c = cur();
  btn.querySelector(".name").textContent = (c && c.node.name) || "电脑";
  btn.setAttribute("aria-label", `切换电脑，当前：${(c && c.node.name) || "电脑"}`);
  if (btn.getAttribute("aria-expanded") === "true") renderNodeMenu();
}

function linkText(l, d = displayOf(l)) {
  return d.state === "online" ? "在线" : conn.label(l, d);
}

// renderNodeMenu fills the node menu: a row per node, with its mark and its
// state in words. A row stays the same element for as long as its node is
// listed, so its mark goes from one state to the next (conn.setMark) and is
// not drawn again.
function renderNodeMenu() {
  const menu = $("node-menu");
  const c = cur();
  let list = menu.querySelector(":scope > ul.list");
  if (!list) {
    list = el("ul", { class: "list" });
    menu.replaceChildren(list, el("div", { class: "row mt-2" }, el("a", { class: "btn small node-add", href: "#/pair", onclick: () => closeNodeMenu() }, uiIcon("plus"), "添加电脑")));
  }
  const rows = new Map([...list.children].map((li) => [li.dataset.node, li]));
  links.forEach((l, i) => {
    const d = displayOf(l);
    let li = rows.get(l.node.id);
    rows.delete(l.node.id);
    if (!li) {
      li = el(
        "li",
        { "data-node": l.node.id },
        el("button", { class: "node", type: "button", "data-node": l.node.id },
          el("span", { class: "title" }),
          el("span", { class: "meta" }, conn.newMark(d.state), el("span", { class: "node-state" })),
          uiIcon("check")),
      );
    }
    const button = li.querySelector("button.node");
    button.onclick = () => chooseNode(l);
    if (l === c) button.setAttribute("aria-current", "true");
    else button.removeAttribute("aria-current");
    button.querySelector(".title").textContent = l.node.name || "电脑";
    let count = button.querySelector(".count");
    if (l.attention.size) {
      if (!count) button.querySelector(".title").after((count = el("span", { class: "badge count" })));
      count.textContent = String(l.attention.size);
    } else count?.remove();
    conn.setMark(button.querySelector(".conn-mark"), d.state);
    button.querySelector(".node-state").textContent = linkText(l, d);
    if (list.children[i] !== li) list.insertBefore(li, list.children[i] || null);
  });
  for (const li of rows.values()) li.remove();
}

function toggleNodeMenu() { uiToggleNodeMenu(); }
function closeNodeMenu() { uiCloseNodeMenu(); }

function chooseNode(l) {
  closeNodeMenu();
  if (l !== cur()) {
    animateNodeChoice();
    state.current = l.node.id;
    save();
  }
  if (l.held) l.retryNow();
  if (!nav.go("#/")) render();
  showStatus();
  renderAttention();
  refreshStatus();
}

// --- attention: approvals and interrupts -----------------------------------

const CLASS_TEXT = {
  network: "网络错误",
  stopped: "对话中断",
  quota: "额度用完",
  billing: "账单问题",
  "model-terms": "模型协议",
  approval: "等待批准",
  question: "等你回答",
  unknown: "未识别的提示",
};

// One notice of a card: the same interrupt replayed on subscribe is the same
// key; a later stop with another reason, attempt or text is a new one.
function attentionDismissKey(data) {
  return [data.card_id || "", data.type || "", data.class || "", data.reason || "", data.attempt || 0, String(data.text || "").slice(0, 64)].join("|");
}

let noticeVersion = 0;
function addAttention(link, conversation, data, at) {
  const key = data.card_id || `${data.class}-${conversation}-${Date.now()}`;
  if (data.card_id && (link.settledAttention.has(key) || link.dismissedAttention.has(attentionDismissKey(data)))) return;
  const old = link.attention.get(key);
  // Subscription replays have their own timestamp but refer to the same action.
  if (old && old.conversation === conversation && old.data.text === data.text && attentionDismissKey(old.data) === attentionDismissKey(data)) return;
  link.attention.set(key, { conversation, data, at: Number(at) || 0, version: ++noticeVersion });
  renderAttention();
}

function dropAttention(link, cardId) {
  if (cardId && link.attention.delete(cardId)) renderAttention();
}

// forgetAttention drops a card and remembers the id, so a notify replayed
// after the answer (this phone, the desktop, or another device) stays gone.
function forgetAttention(link, cardId) {
  if (!link || !cardId) return;
  link.settledAttention.add(cardId);
  if (link.attention.delete(cardId)) renderAttention();
}

// The attention deck. One card stays in normal flow. Two or more are a stack:
// the front card follows a horizontal drag (finger, pen or mouse), and letting
// go past a short way — or with a flick — slides it off and brings the next
// one up. A drag that never locks is still a tap, so 查看 / 允许 keep working.
// The index is remembered by the front card's key, because render() rebuilds
// the cards on every navigation.
const DECK_SLOP = 10;
const DECK_PORTION = 0.28;
const DECK_FLICK = 0.45; // px per ms
const DECK_PEEK = 0;
let deckIndex = 0;
let deckFrontKey = "";
let deckNode = "";
let deckSig = "";
let deckPointer = null;
let deckFlying = false;
let deckPending = false;
let deckSwallow = false;
let deckWheelAt = 0;
let deckBound = false;

function deckCards(box) {
  return [...(box || $("attention")).querySelectorAll(".deck > .card")];
}

function writePager() {
  const box = $("attention");
  const n = deckCards(box).length;
  const pager = box.querySelector(".deck-pager");
  if (!pager) return;
  if (n <= 1) {
    pager.replaceChildren();
    pager.hidden = true;
    return;
  }
  pager.hidden = false;
  let count = pager.querySelector(".deck-count");
  if (!count) {
    pager.replaceChildren(
      el("button", { type: "button", class: "deck-step", "aria-label": "上一张", onclick: () => flyDeck(-1) }, "‹"),
      el("span", { class: "deck-count" }),
      el("button", { type: "button", class: "deck-step", "aria-label": "下一张", onclick: () => flyDeck(1) }, "›"),
    );
    count = pager.querySelector(".deck-count");
  }
  count.textContent = `${deckIndex + 1}/${n}`;
}

// layoutDeck places the stack. dragX is how far the front card is from rest,
// in px (negative means the finger moved left, toward the next card). skip is
// a card already animating off, which keeps the transform it was given.
function layoutDeck(dragX = 0, skip) {
  const box = $("attention");
  const deck = box.querySelector(".deck");
  if (!deck) return;
  const cards = deckCards(box);
  const n = cards.length;
  if (n < 2) {
    delete box.dataset.deck;
    box.classList.remove("is-dragging");
    deck.style.height = "";
    for (const card of cards) {
      card.style.transform = "";
      card.style.opacity = "";
      card.style.zIndex = "";
      card.removeAttribute("data-slot");
      card.removeAttribute("aria-hidden");
    }
    return;
  }
  box.dataset.deck = "stack";
  const width = deck.clientWidth || box.clientWidth || 1;
  const atStart = deckIndex <= 0;
  const atEnd = deckIndex >= n - 1;
  let x = dragX;
  if ((atStart && x > 0) || (atEnd && x < 0)) x *= 0.35;
  cards.forEach((card, i) => {
    if (card === skip) return;
    const rel = i - deckIndex;
    const slot = rel === 0 ? "0" : rel === 1 ? "1" : rel === 2 ? "2" : "rest";
    card.dataset.slot = slot;
    card.style.opacity = "";
    card.style.zIndex = "";
    if (slot === "0") {
      const rot = dragX ? (-x / width) * 5 : 0;
      card.style.transform = x || rot ? `translate3d(${x}px,0,0) rotate(${rot}deg)` : "";
      card.style.pointerEvents = "";
      card.removeAttribute("aria-hidden");
    } else if (rel === -1 && dragX > 0 && !atStart) {
      card.dataset.slot = "in";
      card.style.zIndex = "4";
      card.style.pointerEvents = "none";
      card.style.transform = `translate3d(${x - width}px,0,0)`;
      card.removeAttribute("aria-hidden");
    } else {
      card.style.transform = "";
      card.style.pointerEvents = "";
      card.setAttribute("aria-hidden", "true");
    }
  });
  const front = cards[deckIndex];
  const peek = n - deckIndex - 1 > 0 ? DECK_PEEK : 0;
  if (front) {
    const h = front.offsetHeight;
    if (h > 0) deck.style.height = `${h + peek}px`;
    else if (deck.dataset.measured !== "1") {
      deck.dataset.measured = "1";
      requestAnimationFrame(() => {
        deck.dataset.measured = "";
        if (!deckPointer && !deckFlying) layoutDeck(0);
      });
    }
    watchDeckFront(front);
  }
  writePager();
}

let deckObserver = null;
let deckObserved = null;
function watchDeckFront(front) {
  if (!deckObserver) {
    deckObserver = new ResizeObserver(() => {
      if (deckPointer || deckFlying || $("attention").dataset.deck !== "stack") return;
      const card = deckCards()[deckIndex];
      const deck = $("attention").querySelector(".deck");
      if (!card || !deck) return;
      const peek = deckCards().length - deckIndex - 1 > 0 ? DECK_PEEK : 0;
      const h = card.offsetHeight;
      if (h > 0) deck.style.height = `${h + peek}px`;
    });
  }
  if (deckObserved === front) return;
  deckObserver.disconnect();
  deckObserver.observe(front);
  deckObserved = front;
}

// flyDeck commits a move. step +1 is the next card (the front one leaves to
// the left); -1 brings the previous card back from the left.
function flyDeck(step) {
  const box = $("attention");
  const cards = deckCards(box);
  const to = deckIndex + step;
  if (to < 0 || to >= cards.length || deckFlying) {
    layoutDeck(0);
    return;
  }
  const leave = cards[deckIndex];
  const w = (box.querySelector(".deck") || box).clientWidth || 300;
  const reduced = motionReduced();
  deckFlying = true;
  box.classList.remove("is-dragging");
  deckIndex = to;
  deckFrontKey = cards[to].dataset.motionKey || "";
  if (!reduced) {
    leave.style.transition = "transform var(--motion-slower) var(--ease-out), opacity var(--motion-medium) var(--ease-out)";
    leave.style.zIndex = "4";
    leave.style.transform = `translate3d(${step > 0 ? -(w + 32) : w + 32}px,0,0) rotate(${step > 0 ? -7 : 7}deg)`;
    leave.style.opacity = "0";
  }
  layoutDeck(0, leave);
  const finish = () => {
    if (!deckFlying) return;
    deckFlying = false;
    leave.style.transition = "";
    leave.style.opacity = "";
    leave.style.zIndex = "";
    layoutDeck(0);
    if (deckPending && !deckPointer) {
      deckPending = false;
      renderAttention();
    }
  };
  if (reduced) {
    finish();
    return;
  }
  const onEnd = (ev) => {
    if (ev.target !== leave || ev.propertyName !== "transform") return;
    leave.removeEventListener("transitionend", onEnd);
    finish();
  };
  leave.addEventListener("transitionend", onEnd);
  setTimeout(() => {
    leave.removeEventListener("transitionend", onEnd);
    finish();
  }, 420);
}

function bindDeck() {
  if (deckBound) return;
  deckBound = true;
  const box = $("attention");
  const end = (e) => {
    const drag = deckPointer;
    if (!drag || e.pointerId !== drag.id) return;
    deckPointer = null;
    box.classList.remove("is-dragging");
    if (!drag.locked) {
      if (deckPending) { deckPending = false; renderAttention(); }
      return;
    }
    deckSwallow = true;
    const n = deckCards(box).length;
    const w = box.clientWidth || 1;
    const next = drag.dx <= -w * DECK_PORTION || drag.v <= -DECK_FLICK;
    const prev = drag.dx >= w * DECK_PORTION || drag.v >= DECK_FLICK;
    if (next && deckIndex < n - 1) flyDeck(1);
    else if (prev && deckIndex > 0) flyDeck(-1);
    else {
      layoutDeck(0);
      if (deckPending) { deckPending = false; renderAttention(); }
    }
  };
  box.addEventListener("pointerdown", (e) => {
    deckSwallow = false;
    if (deckFlying || box.dataset.deck !== "stack") return;
    if (e.button !== undefined && e.button !== 0) return;
    deckPointer = { id: e.pointerId, x: e.clientX, y: e.clientY, dx: 0, locked: false, lx: e.clientX, lt: performance.now(), v: 0 };
  });
  box.addEventListener("pointermove", (e) => {
    const drag = deckPointer;
    if (!drag || e.pointerId !== drag.id) return;
    const dx = e.clientX - drag.x;
    const dy = e.clientY - drag.y;
    if (!drag.locked) {
      if (Math.hypot(dx, dy) < DECK_SLOP) return;
      if (Math.abs(dy) > Math.abs(dx)) {
        deckPointer = null;
        return;
      }
      drag.locked = true;
      box.classList.add("is-dragging");
      if (box.setPointerCapture) box.setPointerCapture(e.pointerId);
    }
    if (e.cancelable) e.preventDefault();
    const now = performance.now();
    const dt = now - drag.lt;
    if (dt > 0) drag.v = (e.clientX - drag.lx) / dt;
    drag.lx = e.clientX;
    drag.lt = now;
    drag.dx = dx;
    layoutDeck(dx);
  });
  box.addEventListener("pointerup", end);
  box.addEventListener("pointercancel", end);
  box.addEventListener("click", (e) => {
    if (!deckSwallow) return;
    deckSwallow = false;
    e.preventDefault();
    e.stopPropagation();
  }, true);
  box.addEventListener("keydown", (e) => {
    if (box.dataset.deck !== "stack" || deckFlying) return;
    if (e.target instanceof Element && e.target.closest("textarea, input, select")) return;
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    flyDeck(e.key === "ArrowRight" ? 1 : -1);
  });
  box.addEventListener("wheel", (e) => {
    if (box.dataset.deck !== "stack" || deckFlying || deckPointer) return;
    const horizontal = Math.abs(e.deltaX) > Math.abs(e.deltaY) || e.shiftKey;
    if (!horizontal) return;
    const dx = Math.abs(e.deltaX) > Math.abs(e.deltaY) ? e.deltaX : e.deltaY;
    if (Math.abs(dx) < 16) return;
    e.preventDefault();
    const now = performance.now();
    if (now - deckWheelAt < 480) return;
    deckWheelAt = now;
    flyDeck(dx > 0 ? 1 : -1);
  }, { passive: false });
  window.addEventListener("resize", () => {
    if (box.dataset.deck === "stack" && !deckPointer && !deckFlying) layoutDeck(0);
  });
}

// Approvals can stay in the strip above the page, or move to their own tab.
// The choice is this browser's, like reduced motion, and starts off.
// confirmReturn is the page a confirmation was opened from. Its back control
// returns there. With the approvals page on, it returns to that page instead,
// which is also where a confirmation opened on its own goes.
const approvalsStorageKey = "tether.ui.approvals";
let confirmReturn = "#/";
let approvalsPreference = "off";
try {
  if (window.localStorage.getItem(approvalsStorageKey) === "on") approvalsPreference = "on";
} catch { /* Missing storage keeps the strip. */ }

function approvalsPageOn() {
  return approvalsPreference === "on";
}

function confirmLeave() {
  if (approvalsPageOn()) return "#/approvals";
  return confirmReturn || "#/";
}

function confirmHead(title) {
  const back = iconButton(el("a", { class: "btn back", href: confirmLeave() }), "chevron", "返回");
  return el("div", { class: "head confirm-head" }, back, el("h1", {}, title));
}

// parkAttention puts the strip back on the body before a view is replaced.
// A view that is left is removed, and the strip would go with it.
function parkAttention() {
  const box = $("attention");
  const stack = $("stack");
  if (!box || !stack || box.parentElement === document.body) return;
  document.body.insertBefore(box, stack);
}

function attentionCount() {
  let n = 0;
  for (const link of attentionSources()) {
    n += link.confirms.size;
    for (const { data } of link.attention.values()) if (isApprovalNotice(data)) n++;
  }
  return n;
}

function syncApprovalsTab() {
  const enabled = approvalsPageOn();
  syncCountTab("approvals", "审批", enabled, enabled ? attentionCount() : 0);
}

function syncCountTab(name, label, enabled, count) {
  const tab = document.querySelector(`#tabs a[data-tab="${name}"]`);
  if (!tab) return;
  tab.hidden = !enabled;
  let badge = tab.querySelector(".badge");
  if (enabled && count > 0) {
    if (!badge) {
      badge = el("span", { class: "badge count" });
      tab.querySelector(".tab-icon").append(badge);
    }
    badge.textContent = count > 99 ? "99+" : String(count);
    badge.toggleAttribute("data-wide", count >= 10);
    tab.setAttribute("aria-label", `${label}，${badge.textContent} 条${name === "notices" ? "未读" : ""}`);
  } else {
    badge?.remove();
    tab.setAttribute("aria-label", label);
  }
}

// placeAttention keeps the strip above the page, or moves it onto the
// approvals page. With the switch on, other pages show neither.
function placeAttention(count) {
  const box = $("attention");
  if (!box) return;
  syncApprovalsTab();
  if (!approvalsPageOn()) {
    box.hidden = count === 0;
    return;
  }
  const host = $("approvals-host");
  const empty = $("approvals-empty");
  if (route().name === "approvals" && host) {
    if (box.parentNode !== host) host.append(box);
    box.hidden = count === 0;
    if (empty) empty.hidden = count !== 0;
    return;
  }
  box.hidden = true;
}

function approvalTitle(link, conversation, known) {
  const title = link.titles.get(convKey("cursor", conversation));
  if (!blankTitle(title)) return title;
  if (!blankTitle(known?.title)) return known.title;
  return conversation ? `对话 · ${conversation.slice(0, 8)}` : HOSTS.cursor.label;
}

function approvalHistory(sources) {
  const rows = [];
  for (const link of sources) {
    const machine = link.node.name || "电脑";
    for (const it of link.confirmHistory) {
      rows.push({ machine, title: it.title || CONFIRM_SOURCE[it.source] || it.source,
        at: it.settled, result: CONFIRM_STATE[it.state] || it.state, href: confirmOpen(link, it.id) });
    }
    for (const it of link.handledCards) {
      const href = it.conversation ? `#/${link === cur() ? "" : `at/${link.node.id}/`}c/${encodeURIComponent(it.conversation)}` : "";
      rows.push({ ...it, machine, href });
    }
  }
  return rows.sort((a, b) => b.at - a.at);
}

// presentAttention keeps the deck across the renders that did not change
// which cards are showing, so a swipe is not thrown away by navigation.
function presentAttention(box, made) {
  if (deckPointer || deckFlying) {
    deckPending = true;
    if (!deckPointer) placeAttention(made.length);
    return;
  }
  const nodeId = cur()?.node.id || "";
  if (nodeId !== deckNode) {
    deckNode = nodeId;
    deckIndex = 0;
    deckFrontKey = "";
  }
  const sig = made.map((card) => `${card.dataset.motionKey}\n${card.dataset.version || ""}\n${card.textContent}`).join("\n---\n");
  if (sig === deckSig && box.querySelector(".deck")) {
    placeAttention(made.length);
    return;
  }
  deckSig = sig;
  const keys = made.map((card) => card.dataset.motionKey || "");
  let i = deckFrontKey ? keys.indexOf(deckFrontKey) : 0;
  if (i < 0) i = 0;
  if (i > made.length - 1) i = Math.max(0, made.length - 1);
  deckIndex = made.length ? i : 0;
  deckFrontKey = keys[deckIndex] || "";
  const deck = el("div", { class: "deck" });
  for (const card of made) deck.append(card);
  box.replaceChildren(deck);
  if (made.length > 1) {
    box.dataset.deck = "stack";
    box.append(el("p", { class: "deck-pager", "aria-live": "polite" }));
  } else delete box.dataset.deck;
  box.hidden = made.length === 0;
  layoutDeck(0);
  placeAttention(made.length);
}

const openNotices = new Set();

// attentionSources lists the computer on screen first, then every other one
// this page is connected to. A guest has no approvals or confirmations.
function attentionSources() {
  const out = [];
  const c = cur();
  if (c && !c.guest) out.push(c);
  for (const l of links) if (l !== c && !l.guest) out.push(l);
  return out;
}

// confirmOpen is the address of a request: on another computer it names
// that computer. Opening it does not change the computer on screen.
function confirmOpen(link, id) {
  const enc = encodeURIComponent(id);
  return link === cur() ? `#/confirm/${enc}` : `#/confirm/${link.node.id}/${enc}`;
}

// Lock a decision across the inbox, strip and confirmation page. A repaint
// (or a new version of a stop) creates new controls but cannot start a second
// request. Opening the conversation and reading the reason stay available.
const attentionLocks = new Set();
function groupActions(group, ...buttons) {
  for (const button of buttons) {
    if (button.tagName !== "BUTTON") continue;
    button.dataset.actionGroup = group;
    button.disabled = attentionLocks.has(group);
  }
}

async function decide(button, send) {
  const group = button.dataset.actionGroup;
  if (!group || attentionLocks.has(group) || !button.isConnected) return;
  const lock = (on) => {
    if (on) attentionLocks.add(group);
    else attentionLocks.delete(group);
    for (const b of document.querySelectorAll("button[data-action-group]")) {
      if (b.dataset.actionGroup === group) b.disabled = on;
    }
  };
  lock(true);
  try { await busy(button, send); }
  finally { lock(false); }
}

// renderAttention shows approval and interrupt cards and pending
// confirmations of every connected computer. With more than one computer
// each card is named with its own, and answering it goes there.
// A Cursor question of the conversation on screen is left out: its card is
// there (render() calls this again when the conversation is left).
function renderAttention() {
  renderNodeSwitch();
  const box = $("attention");
  const sources = attentionSources();
  const page = approvalsPageOn();
  if (page && (route().name !== "approvals" || !view()?.querySelector("#approvals-host"))) {
    box.hidden = true;
    if (box.firstChild) box.replaceChildren();
    syncApprovalsTab();
    return;
  }
  if (!page && !sources.some((l) => l.confirms.size || l.attention.size)) {
    box.hidden = true;
    box.replaceChildren();
    deckSig = "";
    placeAttention(0);
    return;
  }
  const made = [];
  for (const link of sources) {
    const here = link === cur();
    const where = sources.length > 1 ? ` · ${link.node.name || "电脑"}` : "";
    const known = page && link.attention.size ? new Map(cachedList(link, "cursor").map(row => [row.id, row])) : null;
    for (const [key, notice] of link.attention) {
      const { conversation, data, at, version } = notice;
      if (page && !isApprovalNotice(data)) continue;
      const row = known?.get(conversation);
      const group = JSON.stringify([link.node.id, "cursor", key]);
      if (data.class === "question" && current?.link === link && current.host === "cursor" && current.id === conversation) continue;
      const isApproval = data.type === "approval";
      const cls = isApproval ? "approval" : data.class;
      const reason = {
        limit: " · 自动恢复已达上限",
        failed: " · 自动处理没成功",
        "auto-limit": ` · 自动续跑已达上限，已试 ${data.attempt || 0} 次`,
        "put-back": " · 消息已放回输入框，在 Cursor 里点 Try again",
        hook: " · hooks 拦截了这次发送",
        hand: " · 已停止",
      }[data.reason];
      const kind = el("p", { class: "kind" }, CLASS_TEXT[cls] || cls, reason || "", where);
      const why = data.text || (data.reason === "put-back" || data.reason === "hook" ? "没有读到具体原因" : "");
      const body = el("p", { class: "body" }, why);
      const actions = el("div", { class: "row" });
      // × remembers this notice: subscribe replay and re-entering the conversation do not bring it back
      const done = (result) => {
        // A newer stop can reuse the same card id before the reply arrives.
        if (link.attention.has(key) && link.attention.get(key) !== notice) return;
        if (page) {
          link.handledCards.unshift({ title: approvalTitle(link, conversation, row), conversation, result, at: Date.now() });
          link.handledCards.length = Math.min(link.handledCards.length, 50);
        }
        if (data.card_id) link.dismissedAttention.add(attentionDismissKey(data));
        link.attention.delete(key);
        renderAttention();
      };
      const ignore = (e) => decide(e.currentTarget, () => done("已忽略"));
      if (isApproval) {
        for (const allow of [true, false]) {
          actions.append(
            el("button", {
              class: allow ? "btn primary small" : "btn small",
              type: "button",
              "data-needs-node": here, // it acts on the node: unavailable while the node on screen is away (conn.js)
              onclick: (e) => decide(e.currentTarget, async () => {
                await link.call("approval.answer", { id: conversation || undefined, card_id: data.card_id, allow });
                done(allow ? "已允许" : "已拒绝");
              }),
            }, allow ? "允许" : "拒绝"),
          );
        }
      } else if (cls === "model-terms") {
        actions.append(
          el("button", { class: "btn primary small", type: "button", "data-needs-node": here, onclick: (e) => decide(e.currentTarget, async () => { await link.call("interrupt.handle", { id: conversation || undefined, class: cls, action: "accept" }); done("已接受"); }) }, "接受"),
          el("button", { class: "btn small", type: "button", "data-needs-node": here, onclick: (e) => decide(e.currentTarget, async () => { await link.call("interrupt.handle", { id: conversation || undefined, class: cls, action: "dismiss" }); done("已关闭"); }) }, "关闭"),
        );
      } else if ((cls === "network" || cls === "stopped" || cls === "billing") && data.reason !== "put-back" && data.reason !== "hook" && data.reason !== "hand") {
        // Resume / Try again on the card when Cursor shows one, else 继续 (a billing card's own buttons are never pressed)
        actions.append(
          el("button", { class: "btn primary small", type: "button", "data-needs-node": here, onclick: (e) => decide(e.currentTarget, async () => { await link.call("agent.continue", { id: conversation || undefined }); done("已请求继续"); }) }, "继续"),
        );
      }
      const open = conversation ? el("a", { class: "btn small card-open", href: `#/${here ? "" : `at/${link.node.id}/`}c/${encodeURIComponent(conversation)}` }, "打开对话") : null;
      const kindText = (CLASS_TEXT[cls] || cls) + (reason || "");
      const kindTail = (reason || "").replace(/^\s*·\s*/, "");
      const bodyDup = !why || why === kindText || why === kindTail || why === (CLASS_TEXT[cls] || cls);
      if (page) {
        const doing = activityWords("cursor", row?.activity, row?.source);
        const activity = doing ? [doing.verb, doing.details].filter(Boolean).join(" · ") : "";
        const dismiss = el("button", { class: "btn small approval-ignore", type: "button", onclick: ignore }, "忽略");
        groupActions(group, dismiss, ...actions.children);
        made.push({ key: group, owner: link, here, version,
          machine: link.node.name || "电脑", title: approvalTitle(link, conversation, row), source: HOSTS.cursor.label,
          project: baseName(row?.workspace), label: CLASS_TEXT[cls] || cls, at,
          message: [kindTail, !bodyDup && why].filter(Boolean).join("\n"), activity,
          icon: isApproval ? "terminal" : "approve", tone: "approval",
          open, dismiss, actions: [...actions.children].reverse() });
        continue;
      }
      // a notice stays one line until its kind is tapped; then the whole reason shows, never cut
      let headKind = kind;
      if (!isApproval && !bodyDup) {
        const opened = openNotices.has(key);
        body.hidden = !opened;
        headKind = el("button", {
          type: "button",
          class: "card-toggle",
          "aria-expanded": String(opened),
          onclick: (e) => {
            const on = !openNotices.has(key);
            if (on) openNotices.add(key);
            else openNotices.delete(key);
            e.currentTarget.setAttribute("aria-expanded", String(on));
            body.hidden = !on;
            layoutDeck(0);
          },
        }, el("span", { class: "kind" }, kindText + where), uiIcon("chevron"));
      }
      const close = el("button", { type: "button", class: "dock-close card-close", "aria-label": "关闭", onclick: ignore }, uiIcon("close"));
      groupActions(group, close, ...actions.children);
      const head = el("div", { class: "card-head" }, headKind, open, ...actions.childNodes, close);
      const parts = [head];
      if (!bodyDup) parts.push(body);
      made.push(el("article", { "data-motion-key": here ? key : `${link.node.id}-${key}`, "data-version": version, class: `card ${isApproval ? "approval" : cls === "billing" || cls === "quota" ? "bad" : "warn"}` }, ...parts));
    }
  }
  const onScreen = route();
  for (const pc of sources) {
    for (const it of pc.confirms.values()) {
      // the request on screen is the page itself; its card would say it twice
      if (onScreen.name === "confirm" && onScreen.id === it.id && confirmLink(onScreen) === pc) continue;
      const where = pc.node.name || "电脑";
      const here = pc === cur();
      const auth = it.source === "tether-auth";
      const group = JSON.stringify([pc.node.id, "confirm", it.id]);
      const confirm = (actions) => ({ key: group, owner: pc, here,
        title: it.title || CONFIRM_SOURCE[it.source] || it.source, machine: where, at: it.created,
        label: auth ? "要你批准的改动" : "等你确认", source: CONFIRM_SOURCE[it.source] || it.source,
        message: it.summary, tone: "approval", icon: "approve", actions,
        open: el("a", { class: `btn small card-open${auth ? "" : " primary"}`, href: confirmOpen(pc, it.id) }, "查看") });
      if (auth) {
        const grantHint = `这台设备还没被允许回答确认：在那台电脑上运行 tether devices grant ${state.device.id} confirm.answer`;
        const answer = (result, done) => (e) =>
          decide(e.currentTarget, async () => {
            try {
              const res = await pc.call("confirm.answer", { id: it.id, result });
              pc.confirms.delete(it.id);
              renderAttention();
              toast(res.already ? `已经${CONFIRM_STATE[res.request.state] || "处理"}过了` : done);
            } catch (err) {
              if (err.code === "unauthorized") {
                pc.answerDenied = true;
                renderAttention();
                throw new Error(grantHint);
              }
              throw err;
            }
          });
        const actions = el("div", { class: "row" });
        if (pc.answerDenied) {
          actions.append(el("p", { class: "form-error", role: "alert" }, grantHint));
        } else {
          actions.append(
            el("button", { class: "btn primary small", type: "button", "data-needs-node": here, onclick: answer("approve", "已批准") }, "批准"),
            el("button", { class: "btn small", type: "button", "data-needs-node": here, onclick: answer("reject", "已拒绝") }, "拒绝"),
          );
        }
        groupActions(group, ...actions.children);
        if (page) {
          made.push(confirm([...actions.children].reverse()));
          continue;
        }
        actions.append(el("a", { class: "btn small", href: confirmOpen(pc, it.id) }, "查看"));
        made.push(
          el(
            "article",
            { "data-motion-key": `confirm-${pc.node.id}-${it.id}`, class: "card approval" },
            el("p", { class: "kind" }, "要你批准的改动 · ", where),
            el("p", { class: "body" }, it.summary || ""),
            actions,
          ),
        );
        continue;
      }
      if (page) {
        made.push(confirm([]));
        continue;
      }
      made.push(
        el(
          "article",
          { "data-motion-key": `confirm-${pc.node.id}-${it.id}`, class: "card approval" },
          el("p", { class: "kind" }, "等你确认 · ", where, " · ", it.title || it.source),
          el("p", { class: "body" }, it.summary || ""),
          el("div", { class: "row" }, el("a", { class: "btn primary small", href: confirmOpen(pc, it.id) }, "查看")),
        ),
      );
    }
  }
  if (page) {
    deckSig = "";
    deckObserver?.disconnect();
    deckObserved = null;
    delete box.dataset.deck;
    paintApprovals(view(), box, made, approvalHistory(sources));
    placeAttention(made.length);
    return;
  }
  presentAttention(box, made);
  animateAttention();
}

// --- confirmation requests ---------------------------------------------------
// A program on the node's computer asks before it acts (confirm.submit);
// this page lists the pending ones (confirm.list), shows one in full
// (confirm.read) and answers it (confirm.answer, granted per device). Every
// settlement anywhere arrives as confirm.changed and the card goes.

const CONFIRM_SOURCE = { dingduty: "钉钉", "tether-auth": "tether", "tether-origin": "tether" };
const CONFIRM_STATE = { approved: "已同意", edited: "已改稿后同意", rejected: "已拒绝", chosen: "已选择", expired: "已过期", withdrawn: "已撤回", pending: "等你确认" };

async function loadConfirms(link) {
  // A device paired before confirm.list existed is refused; ask once only,
  // since the node closes a session after three refusals.
  if (!link.ready || link.confirmDenied) return;
  if (link.confirmLoading) {
    link.confirmAgain = true; // one more list after the one in flight, however many changes arrive
    return;
  }
  link.confirmLoading = true;
  let res;
  try {
    res = await link.call("confirm.list", {});
  } catch (e) {
    if (e.code !== "unauthorized" && e.code !== "unsupported") res = null;
    else {
      link.confirmDenied = true;
      res = { requests: [] };
    }
  } finally {
    link.confirmLoading = false;
  }
  if (link.confirmAgain && !link.confirmDenied) {
    link.confirmAgain = false;
    // A change arrived after this read started. Never put a settled card back.
    return loadConfirms(link);
  }
  if (!res) return;
  link.confirms = new Map((res.requests || []).filter((r) => r.state === "pending").map((r) => [r.id, r]));
  link.confirmHistory = (res.requests || []).filter(r => r.state !== "pending" && r.settled)
    .map(({ id, title, source, state, settled }) => ({ id, title, source, state, settled }));
  renderAttention();
  const r = route();
  if (r.name === "confirm" && confirmLink(r) === link && !link.confirms.has(r.id) && confirmShown === r.id) renderConfirm(r);
}

// confirmLink is the computer a confirmation address names, else the one
// that lists the request, else the one on screen.
function confirmLink(r) {
  return (r.node && links.find((l) => l.node.id === r.node && !l.guest)) || links.find((l) => !l.guest && l.confirms.has(r.id)) || cur();
}

// primeConfirms loads a link's requests once per connection.
function primeConfirms(link) {
  if (!link || !link.ready || link.confirmsPrimed) return;
  link.confirmsPrimed = true;
  loadConfirms(link);
}

let confirmShown = ""; // the request the confirm view shows

// A ding-duty confirmation body is one line per incoming message ("12:29 来信：…"),
// then "查到：" notes and a "草稿：" copy of the draft. The page keeps those as
// three sections: the incoming lines as bubbles, every "查到：" line in its own
// block (a quoted line stays there), and the draft under its own heading. Media
// arrives as the raw markdown the listener stored. A picture is the picture
// when the line carries an https image, and a blank slot otherwise. The media
// id is never written into the page.
const DUTY_SLOT = /!?\[[^\[\]\n]{0,12}\]\((?:mediaId|downloadCode|@)[^)\n]*\)|!\[([^\[\]\n]{0,12})\]\((https:\/\/[^)\s]+)\)|\[(?:图片|图像|照片)\]|（带图片）|\(带图片\)/g;

function dutyFill(node, text) {
  const re = new RegExp(DUTY_SLOT.source, "g");
  let last = 0;
  let match;
  let any = false;
  while ((match = re.exec(text))) {
    any = true;
    if (match.index > last) node.append(text.slice(last, match.index));
    const url = match[2] || "";
    if (url && /\.(?:png|jpe?g|gif|webp)(?:$|\?)/i.test(url)) {
      const img = el("img", { class: "duty-pic", alt: "图片", src: url });
      img.addEventListener("click", () => dutyZoom(url));
      node.append(img);
    } else node.append(el("span", { class: "duty-hold", role: "img", "aria-label": "图片" }, "图片"));
    last = match.index + match[0].length;
  }
  if (!any) node.append(text);
  else if (last < text.length) node.append(text.slice(last));
}

function dutyZoom(src) {
  const dialog = el("dialog", { class: "duty-zoom" }, el("img", { alt: "图片", src }));
  dialog.addEventListener("click", () => dialog.close());
  dialog.addEventListener("close", () => dialog.remove());
  document.body.append(dialog);
  dialog.showModal();
}

// sectionView shows a body written in parts: a "## " line opens a part that
// stays open, a "### " line one that starts folded. Text before the first
// heading means the body is not written in parts, and it shows as it is.
function sectionView(body) {
  const parts = [];
  let current = null;
  for (const line of String(body || "").split(/\r?\n/)) {
    const head = /^(#{2,3}) +(\S.*)$/.exec(line);
    if (head) {
      current = { folded: head[1] === "###", title: head[2].trim(), lines: [] };
      parts.push(current);
      continue;
    }
    if (!current) {
      if (line.trim()) return null;
      continue;
    }
    current.lines.push(line);
  }
  if (!parts.length) return null;
  const wrap = el("div", { class: "confirm-parts" });
  for (const part of parts) {
    const text = part.lines.join("\n").trim();
    if (!text) continue;
    const content = el("div", { class: "confirm-part-text" }, text);
    wrap.append(part.folded
      ? el("details", { class: "confirm-part folded" }, el("summary", { class: "confirm-kicker" }, part.title), content)
      : el("section", { class: "confirm-part" }, el("p", { class: "confirm-kicker" }, part.title), content));
  }
  return wrap;
}

// dutyView renders a ding-duty body as separate sections. Anything else stays
// a plain block, so other confirmation programs are unchanged.
function dutyView(body) {
  const letters = [];
  const notes = [];
  let current = null;
  let duty = false;
  for (const line of String(body || "").split("\n")) {
    const letter = /^(\d{1,2}:\d{2})\s+来信：(.*)$/.exec(line);
    if (letter) {
      duty = true;
      current = { time: letter[1], text: letter[2] };
      letters.push(current);
      continue;
    }
    const found = /^查到：(.*)$/.exec(line);
    if (found) {
      duty = true;
      current = null;
      if (found[1].trim()) notes.push(found[1].trim());
      continue;
    }
    if (/^草稿：/.test(line) || /^拟稿：/.test(line)) {
      current = null;
      continue;
    }
    if (/^(?:要你定|方案\s)/.test(line)) {
      current = null;
      if (line.trim()) notes.push(line.trim());
      continue;
    }
    if (!line) {
      current = null;
      continue;
    }
    if (current) current.text += "\n" + line;
    else if (duty) notes.push(line);
  }
  if (!duty || (!letters.length && !notes.length)) return null;
  const wrap = el("div", { class: "duty" });
  if (letters.length) {
    const chat = el("div", { class: "duty-chat" });
    let stamp = "";
    for (const row of letters) {
      if (row.time && row.time !== stamp) {
        chat.append(el("div", { class: "duty-time" }, row.time));
        stamp = row.time;
      }
      const bubble = el("div", { class: "bubble duty" });
      dutyFill(bubble, row.text);
      chat.append(bubble);
    }
    wrap.append(el("section", { class: "duty-part" }, el("h2", { class: "duty-kicker" }, "原始消息"), chat));
  }
  if (notes.length) {
    const box = el("div", { class: "duty-notes" });
    for (const note of notes) {
      const p = el("p", {});
      dutyFill(p, note);
      box.append(p);
    }
    wrap.append(el("section", { class: "duty-part" }, el("h2", { class: "duty-kicker" }, "查到"), box));
  }
  return wrap;
}

async function renderConfirm(r0) {
  const id = r0.id;
  confirmShown = id;
  const link = confirmLink(r0);
  const head = confirmHead("确认");
  view().replaceChildren(head, el("p", { class: "hint" }, "加载中"));
  let r;
  try {
    r = await link.call("confirm.read", { id });
  } catch (e) {
    if (confirmShown !== id) return;
    view().replaceChildren(head, el("p", { class: "hint" }, e.code === "bad_request" ? "这条确认已经不在了。" : errorText(e)));
    return;
  }
  if (confirmShown !== id || route().name !== "confirm") return;
  const auth = r.source === "tether-auth";
  const where = attentionSources().length > 1 ? `${link.node.name || "电脑"} · ` : "";
  const pending = r.state === "pending";
  const meta = [where + (CONFIRM_SOURCE[r.source] || r.source), CONFIRM_STATE[r.state] || r.state];
  if (pending && r.expires) meta.push(`${when(r.expires)} 前有效`);
  const parts = [confirmHead(auth ? "要你批准的改动" : r.title || "确认"), el("p", { class: "confirm-meta" }, meta.join(" · "))];
  if (r.summary) parts.push(el("p", { class: "confirm-lead" }, r.summary));
  if (r.body && !auth) parts.push(sectionView(r.body) || dutyView(r.body) || el("pre", { class: "confirm-body" }, r.body));
  if (r.body && auth && r.body !== r.summary) parts.push(el("pre", { class: "confirm-body" }, r.body));
  const drafter = /^拟稿：(.+)$/m.exec(r.body || "")?.[1]?.trim() || "";
  if (!pending) {
    parts.push(el("p", { class: "confirm-done" }, "已处理，不用再操作。"));
    view().replaceChildren(...parts);
    return;
  }
  const grantHint = `这台设备还没被允许回答确认：在那台电脑上运行 tether devices grant ${state.device.id} confirm.answer`;
  if (link.answerDenied) {
    parts.push(el("p", { class: "form-error", role: "alert" }, grantHint));
    view().replaceChildren(...parts);
    return;
  }
  const answer = (args, done) => async (e) =>
    decide(e.currentTarget, async () => {
      let res;
      try {
        res = await link.call("confirm.answer", { id, ...args });
      } catch (err) {
        if (err.code === "unauthorized") {
          link.answerDenied = true; // once: the node closes a session after three refusals
          renderConfirm(r0);
          throw new Error(grantHint);
        }
        throw err;
      }
      link.confirms.delete(id);
      renderAttention();
      toast(res.already ? `已经${CONFIRM_STATE[res.request.state] || "处理"}过了` : done);
      nav.go(confirmLeave(), "back");
    });
  let draft = null;
  if (r.draft && !auth) {
    draft = r.editable ? el("textarea", { class: "confirm-draft", rows: "4", "aria-label": "要发出的内容" }) : el("pre", { class: "confirm-body" }, r.draft);
    if (r.editable) draft.value = r.draft;
    const section = el("section", { class: "duty-part" }, el("h2", { class: "duty-kicker" }, "草稿"), draft);
    if (drafter) section.append(el("p", { class: "confirm-drafter" }, "拟稿：" + drafter));
    parts.push(section);
  }
  // a choice that needs a few words opens this box on its first tap and goes on the next
  const note = el("textarea", { class: "confirm-note", rows: "2", "aria-label": "说明" });
  const noteLabel = el("h2", { class: "confirm-kicker" }, "说明");
  const notePart = el("section", { class: "confirm-note-part", hidden: true }, noteLabel, note);
  let noteFor = "";
  const buttons = el("div", { class: "confirm-actions" });
  if (auth) {
    buttons.append(el("button", { class: "btn primary", type: "button", onclick: answer({ result: "approve" }, "已批准") }, "批准"));
  } else if (r.draft) {
    buttons.append(
      el("button", {
        class: "btn primary",
        type: "button",
        onclick: (e) => {
          let text = "";
          if (r.editable) {
            const typed = draft.value.trim();
            if (!typed) {
              toast("要发出的内容是空的：写点什么，或者选拒绝", "error");
              draft.focus();
              return;
            }
            text = typed === r.draft.trim() ? "" : typed; // "" = approve exactly what was shown
          }
          answer({ result: "approve", text }, text ? "已改稿后同意" : "已同意")(e);
        },
      }, "同意"),
    );
  }
  for (const c of r.choices || []) {
    buttons.append(
      el("button", {
        class: "btn",
        type: "button",
        onclick: (e) => {
          const text = c.input === "text" ? note.value.trim() : "";
          if (c.input === "text" && !text) {
            if (notePart.hidden || noteFor !== c.id) {
              noteFor = c.id;
              noteLabel.textContent = `${c.label}：说明`;
              note.placeholder = c.hint || "写几句";
              notePart.hidden = false;
              note.focus();
              return;
            }
            toast(`「${c.label}」要先在说明里写${c.hint ? "：" + c.hint : "几句"}`, "error");
            note.focus();
            return;
          }
          answer({ result: "choose", choice: c.id, text }, `已选：${c.label}`)(e);
        },
      }, c.label),
    );
  }
  buttons.append(el("button", { class: "btn confirm-reject", type: "button", onclick: (e) => answer({ result: "reject" }, "已拒绝")(e) }, "拒绝"));
  groupActions(JSON.stringify([link.node.id, "confirm", id]), ...buttons.children);
  parts.push(notePart, buttons, el("p", { class: "confirm-foot" }, "过期或拒绝都不会执行。"));
  view().replaceChildren(...parts);
}

// --- notices -------------------------------------------------------------------
// A program on the node's computer says how something ended (notice.submit);
// this page lists the unread ones under the confirmation cards (notice.list),
// from every connected computer, and shows one in full (notice.read, which
// marks it read there). notice.changed carries only id, source and state: a
// new one, one read anywhere, or one gone.

const NOTICE_FOLD = 10; // rows shown before 「再显示 N 条」
let noticesOpen = false; // the rows past the fold are shown
let noticeShown = ""; // the notice the notice view shows
let noticeRead = ""; // the one it has read; a reconnect reads it again until then

// The notice tab is this browser's choice, like the approvals page, and starts off.
const noticeTabKey = "tether.ui.notice-tab";
let noticeTabPreference = "off";
try {
  if (window.localStorage.getItem(noticeTabKey) === "on") noticeTabPreference = "on";
} catch { /* Missing storage keeps the group on the list. */ }

function noticeTabOn() {
  return noticeTabPreference === "on";
}

async function loadNotices(link) {
  // refused once, never asked again: the node closes a session after three refusals
  if (!link.ready || link.noticeDenied) return;
  if (link.noticeLoading) {
    link.noticeAgain = true;
    return;
  }
  link.noticeLoading = true;
  let res;
  try {
    res = await link.call("notice.list", {});
  } catch (e) {
    if (e.code !== "unauthorized" && e.code !== "unsupported") res = null;
    else {
      link.noticeDenied = true;
      res = { notices: [] };
    }
  } finally {
    link.noticeLoading = false;
  }
  if (link.noticeAgain && !link.noticeDenied) {
    link.noticeAgain = false;
    loadNotices(link);
  }
  if (!res) return;
  link.notices = new Map((res.notices || []).filter((n) => n && typeof n.id === "string").map((n) => [n.id, n]));
  paintNotices();
}

// primeNotices loads a link's notices once per connection.
function primeNotices(link) {
  if (!link || !link.ready || link.noticesPrimed) return;
  link.noticesPrimed = true;
  loadNotices(link);
}

// noticeLink is the computer a notice address names (none when it is not
// known here: another computer's notice of the same id must not be read),
// else the one that lists the notice, else the one on screen.
function noticeLink(r) {
  if (r.node) return links.find((l) => l.node.id === r.node && !l.guest) || null;
  return links.find((l) => !l.guest && l.notices.has(r.id)) || cur();
}

// noticeOpen is the address of a notice: on another computer it names that
// computer, and opening it does not change the computer on screen.
function noticeOpen(link, id) {
  const enc = encodeURIComponent(id);
  return link === cur() ? `#/notice/${enc}` : `#/notice/${link.node.id}/${enc}`;
}

function noticeSource(source) {
  return (Object.hasOwn(CONFIRM_SOURCE, source) && CONFIRM_SOURCE[source]) || source || "";
}

// noticeRows is every notice of the connected computers, newest first.
function noticeRows(sources = attentionSources()) {
  const rows = [];
  for (const link of sources) for (const n of link.notices.values()) rows.push({ link, n });
  return rows.sort((a, b) => (Number(b.n.created) || 0) - (Number(a.n.created) || 0) || String(b.n.id).localeCompare(String(a.n.id)));
}

// noticeRow is one notice in a list: the unread dot, source · title on one
// line, its time on the right, and, when more than one computer is
// connected, the computer as a tag under the title, where the title's text
// starts.
function noticeRow(link, n, many) {
  const unread = n.state === "unread";
  const words = [noticeSource(n.source), n.title].filter(Boolean).join(" · ");
  // no title means this device may list but not read notices there: not a link,
  // since every refused read counts toward the node closing the session
  const readable = typeof n.title === "string" && n.title !== "" && !link.noticeReadDenied;
  const a = el(
    readable ? "a" : "div",
    readable
      ? { class: "conv notice-row", href: noticeOpen(link, n.id), "data-state": unread ? "unread" : "read" }
      : { class: "conv notice-row", "aria-disabled": "true", title: "这台设备没有查看通知的授权", "data-state": unread ? "unread" : "read" },
    el("span", { class: "title" }, el("span", { class: "list-dot", "data-kind": unread ? "unread" : null }, el("span", { class: "list-dot-face" })), unread ? el("span", { class: "visually-hidden" }, "未读 ") : null, words),
    el("span", { class: "when" }, shortWhen(Number(n.created))),
  );
  if (many) a.append(el("span", { class: "meta notice-meta" }, el("span", { class: "badge notice-node" }, link.node.name || "电脑")));
  return el("li", { "data-updated": Number(n.created) || 0 }, a);
}

function refreshNotices() {
  const refresh = $("notice-refresh");
  if (refresh) return busy(refresh, () => Promise.all(attentionSources().map(loadNotices)));
}

function renderNotices() {
  const refresh = iconButton(el("button", { id: "notice-refresh", class: "btn small refresh-list", type: "button", onclick: refreshNotices }), "refresh", "刷新");
  view().replaceChildren(
    el("div", { class: "head list-head" }, el("h1", {}, "通知"), refresh),
    el("ul", { class: "list", id: "notice-history", "aria-label": "通知记录" }),
  );
  paintNotices();
}

// paintNotices draws the notices on the list page. On the 通知 tab the list
// is every notice, read ones too. Elsewhere it is the 通知 group above the
// conversations, with only the unread ones, folded past ten; the group is
// not there when none is unread, or when the 通知 tab is on.
function paintNotices() {
  const sources = attentionSources();
  const many = sources.length > 1;
  const all = noticeRows(sources);
  const unread = all.filter(({ n }) => n.state === "unread");
  syncCountTab("notices", "通知", noticeTabOn(), unread.length);
  const historyList = $("notice-history");
  if (historyList) {
    historyList.replaceChildren(...(all.length ? all.map(({ link, n }) => noticeRow(link, n, many)) : [el("li", { class: "empty" }, "还没有通知")]));
  }
  paintNoticeGroup($("conv-list"), unread, many);
}

function paintNoticeGroup(ul, unread, many = attentionSources().length > 1) {
  const v = ul?.parentElement;
  if (!v) return;
  let box = v.querySelector(":scope > #notices");
  const rows = noticeTabOn() ? [] : unread || noticeRows().filter(({ n }) => n.state === "unread");
  if (!rows.length) {
    box?.remove();
    return;
  }
  if (!box) box = el("section", { id: "notices", class: "notices", "aria-label": "通知" });
  if (box.nextElementSibling !== ul) v.insertBefore(box, ul);
  const list = el("ul", { class: "list", id: "notice-list" });
  for (const { link, n } of noticesOpen ? rows : rows.slice(0, NOTICE_FOLD)) list.append(noticeRow(link, n, many));
  const parts = [el("h2", { class: "notices-head" }, "通知"), list];
  if (!noticesOpen && rows.length > NOTICE_FOLD) {
    parts.push(el("button", {
      type: "button",
      class: "btn small notices-more",
      onclick: () => {
        noticesOpen = true;
        paintNotices();
      },
    }, `再显示 ${rows.length - NOTICE_FOLD} 条`));
  }
  box.replaceChildren(...parts);
}

function noticeHead(title) {
  const back = iconButton(el("a", { class: "btn back", href: confirmReturn || "#/" }), "chevron", "返回");
  return el("div", { class: "head confirm-head" }, back, el("h1", {}, title));
}

// renderNotice reads a notice on its own computer and shows it; the body is
// written in parts as a confirmation's is. The read marks it read there.
async function renderNotice(r0) {
  const id = r0.id;
  noticeShown = id;
  noticeRead = "";
  const link = noticeLink(r0);
  const head = noticeHead("通知");
  const waiting = () => view().replaceChildren(head, el("p", { class: "hint" }, "还没连上那台电脑，连上后就显示。"));
  if (!link || !link.ready) {
    waiting();
    return;
  }
  const denied = () => view().replaceChildren(head, el("p", { class: "hint" }, "这台设备没有查看通知的授权，在电脑上 tether devices grant 补上 notice.read。"));
  if (link.noticeReadDenied) {
    denied();
    return;
  }
  view().replaceChildren(head, el("p", { class: "hint" }, "加载中"));
  let n;
  try {
    n = await link.call("notice.read", { id });
  } catch (e) {
    if (e.code === "unauthorized") {
      link.noticeReadDenied = true;
      paintNotices();
    }
    if (noticeShown !== id || route().name !== "notice") return;
    if (conn.notConnected(e)) {
      waiting();
      return;
    }
    if (e.code === "unauthorized") {
      denied();
      return;
    }
    if (e.code === "bad_request") {
      link.notices.delete(id);
      paintNotices();
    }
    view().replaceChildren(head, el("p", { class: "hint" }, e.code === "bad_request" ? "这条通知已经不在了。" : errorText(e)));
    return;
  }
  if (noticeShown !== id || route().name !== "notice") return;
  noticeRead = id;
  const row = link.notices.get(id);
  if (row) link.notices.set(id, { ...row, state: "read", title: n.title || row.title });
  paintNotices();
  const where = attentionSources().length > 1 ? `${link.node.name || "电脑"} · ` : "";
  const meta = [where + noticeSource(n.source), when(Number(n.created))].filter(Boolean);
  const parts = [noticeHead(n.title || "通知"), el("p", { class: "confirm-meta" }, meta.join(" · "))];
  if (n.body) parts.push(sectionView(n.body) || el("pre", { class: "confirm-body" }, n.body));
  // a notice the node wrote about one of its conversations opens it, on its computer
  if (HOST_IDS.includes(n.host) && typeof n.conversation === "string" && n.conversation) {
    const to = convHash(n.host, n.conversation);
    parts.push(el("div", { class: "row notice-open" }, el("a", { class: "btn", href: link === cur() ? to : `#/at/${link.node.id}${to.slice(1)}` }, "打开这个对话")));
  }
  view().replaceChildren(...parts);
}

// --- Web Push ------------------------------------------------------------------
// The node announces new and settled requests through the browser's push
// service; the payload has no content (sw.js). iOS delivers it only to the
// page added to the home screen, and asks for permission on a real tap.

function b64urlBytes(s) {
  const pad = "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob((s + pad).replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(bin, (ch) => ch.charCodeAt(0));
}

// Compare the browser key with the unpadded base64url form used by the node.
function subscriptionKey(sub) {
  const key = sub?.options?.applicationServerKey;
  return key ? b64url(new Uint8Array(key)) : "";
}

function pushKey(cfg) {
  return cfg?.enabled && typeof cfg.public_key === "string" ? cfg.public_key.replace(/=+$/, "") : "";
}

// serviceWorker.ready never rejects, even if registration failed at boot.
let worker = null;
async function pushManager() {
  if (!await worker) throw new Error("通知服务未就绪，请刷新后重试");
  return (await navigator.serviceWorker.ready).pushManager;
}

let pushEnabling = false;
let pushPaint = 0;
let pushGeneration = 0; // a switch invalidates replies about the old browser subscription

function pushPermission() {
  if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) return "unsupported";
  return Notification.permission;
}

// Permission belongs to the browser, not to a computer. Only a real tap in
// the undecided state may prompt; reconnects only reuse a matching subscription.
async function enablePush(items, allowPrompt) {
  if (pushEnabling) return;
  const key = pushKey(items[0]?.pushCfg);
  if (!key || !items.some((l) => l.ready)) return;
  pushEnabling = true;
  try {
    const permission = pushPermission();
    const result = allowPrompt && permission === "default" ? await Notification.requestPermission() : permission;
    if (result !== "granted") return;
    const manager = await pushManager();
    let sub = await manager.getSubscription();
    if (sub && subscriptionKey(sub) !== key) {
      if (!await askConfirm(`切换到「${pushNames(items)}」后，这台设备将不再收到原来那组电脑的通知。`, { title: "切换通知来源？", accept: "切换来源" })) return;
      // Verify the destination before giving up a working subscription.
      await Promise.all(items.map((l) => syncPush(l, true)));
      if (!items.some((l) => l.ready && pushKey(l.pushCfg) === key)) throw new Error("电脑的推送设置已变化，请重试");
      if (!await sub.unsubscribe()) throw new Error("未能切换来源，请重试");
      pushGeneration++;
      sub = null;
    }
    if (!sub) await manager.subscribe({ userVisibleOnly: true, applicationServerKey: b64urlBytes(key) });
    await Promise.all(links.filter((l) => pushKey(l.pushCfg) === key).map((l) => syncPush(l, true)));
  } finally {
    pushEnabling = false;
    paintPushGaps();
  }
}

// The kinds of push a device may turn off, in the order the node wants them;
// which ones are off is kept on the device and sent with every push.subscribe.
const PUSH_MUTE_KEY = "tether.push.mute";
const PUSH_KINDS = [["done", "对话完成"], ["error", "对话出错停止"], ["ask", "提问与审批"], ["notice", "任务结果"]];
function pushMute() {
  try {
    const v = JSON.parse(localStorage.getItem(PUSH_MUTE_KEY) || "[]");
    return Array.isArray(v) ? PUSH_KINDS.map(([k]) => k).filter((k) => v.includes(k)) : [];
  } catch (_) {
    return [];
  }
}

// push.config's subscribed flag covers any address for this device. Only a
// successful registration on this computer confirms the current address and
// preferences. Keep the receipt per pair, never the subscription's auth keys.
function pushReceiptKey(link) {
  return `tether.push.receipt.${state.device.id}.${link.node.id}`;
}

function pushReceipt(link) {
  try {
    return JSON.parse(localStorage.getItem(pushReceiptKey(link)) || "null");
  } catch (_) {
    return null; // a missing or unreadable receipt calls for a fresh sync
  }
}

function pushRegistered(link, sub, receipt) {
  if (!sub || !link.pushCfg?.subscribed || !receipt) return false;
  return receipt.endpoint === sub.endpoint && receipt.key === subscriptionKey(sub);
}

function pushCurrent(link, sub, receipt = pushReceipt(link)) {
  return pushRegistered(link, sub, receipt) && receipt.mute === pushMute().join();
}

function pushFailure(stage, error) {
  if (stage === "preferences" && error.code === "unauthorized") return "preferences-denied";
  if (stage === "preferences" && error.code === "unsupported") return "preferences-upgrade";
  if (error.code === "unauthorized") return "请先在电脑上允许这台设备设置通知";
  if (error.code === "unsupported") return "请先更新电脑上的 Tether";
  if (stage !== "registration") return stage;
  const message = nodeRaw(error);
  if (message.endsWith("is not a known push service")) return "unsupported-service";
  if (/^(auth|p256dh) is not a valid key$|^endpoint /.test(message)) return "invalid-subscription";
  if (message.startsWith("webpush: save subscriptions:")) return "save-failed";
  return stage;
}

// Different computers run independently. On one computer, always finish the
// previous write before reading the latest browser subscription and choices.
function syncPush(link, manual = false) {
  if (!link.ready || link.guest) return;
  const connection = link.conn;
  const live = () => link.ready && link.conn === connection;
  const task = (link.pushTask || Promise.resolve()).then(async () => {
    if (!live()) return;
    let cfg, generation;
    let cleaning = false;
    let reason = "无法读取推送设置";
    try {
      cfg = await guardedCall(link, "push.config", {}, manual);
      if (!live()) return;
      link.pushCfg = cfg;
      const key = pushKey(cfg);
      if (!key || pushPermission() !== "granted") return;
      generation = pushGeneration;
      reason = "无法读取浏览器推送地址";
      const sub = await (await pushManager()).getSubscription();
      if (!live() || generation !== pushGeneration || subscriptionKey(sub) !== key || pushPermission() !== "granted") return;
      let receipt = pushReceipt(link);
      if (!pushCurrent(link, sub, receipt)) {
        const { endpoint, keys } = sub.toJSON();
        const mute = pushMute();
        reason = pushRegistered(link, sub, receipt) ? "preferences" : "registration";
        await guardedCall(link, "push.subscribe", { endpoint, keys, mute }, manual);
        if (!live() || generation !== pushGeneration) return;
        // A node keeps at most four addresses per device. Retain cleanup work
        // until acknowledged, even if another renewal happens in the meantime.
        const previous = receipt?.key === key ? [...(receipt.pending || []), receipt.endpoint] : [];
        const pending = previous.filter((old) => old && old !== endpoint).slice(-3);
        receipt = { endpoint, key, mute: mute.join(), pending };
        reason = "浏览器未能保存连接状态";
        localStorage.setItem(pushReceiptKey(link), JSON.stringify(receipt));
        localStorage.removeItem("tether.push.endpoint"); // the legacy address had no record of its recipients
        link.pushCfg = { ...cfg, subscribed: true };
      }
      cleaning = true;
      while (receipt.pending?.length) {
        await guardedCall(link, "push.unsubscribe", { endpoint: receipt.pending[0] }, manual);
        if (!live() || generation !== pushGeneration) return;
        receipt.pending.shift();
        localStorage.setItem(pushReceiptKey(link), JSON.stringify(receipt));
      }
    } catch (e) {
      if (!live() || (generation !== undefined && generation !== pushGeneration)) return;
      if (cleaning) return; // the subscription works; the receipt keeps the retry visible
      reason = pushFailure(reason, e);
      link.pushCfg = cfg ? { ...cfg, subscribed: false, reason } : { unavailable: true, reason };
    }
  }).finally(() => {
    if (link.pushTask === task) link.pushTask = null;
    paintPushGaps();
  });
  link.pushTask = task;
  return task;
}

function pushNames(items) {
  return items.map((l) => l.node.name || "电脑").join("、");
}

// One permission prompt per browser. Once granted, group missing registrations
// by application server key, not by computer or by the current tab.
async function paintPushGaps() {
  const box = document.getElementById("push-gaps");
  const paint = ++pushPaint;
  if (!box || pushEnabling) return;
  const status = (text) => box.replaceChildren(el("p", { class: "hint push-gap" }, text));
  const permission = pushPermission();
  if (permission === "unsupported") return status("这里收不了推送。iPhone 请先在 Safari 添加到主屏幕，再从主屏幕打开。");
  if (permission === "denied") return status("通知权限已关闭，请在浏览器或系统设置中允许通知。");
  let sub;
  if (permission === "granted") {
    try {
      sub = await (await pushManager()).getSubscription();
    } catch (_) {
      if (paint === pushPaint) status("暂时无法读取浏览器推送地址，请刷新后重试。");
      return;
    }
    if (paint !== pushPaint || !box.isConnected || pushEnabling) return;
  }
  const online = links.filter((l) => !l.guest && l.ready);
  const groups = new Map();
  for (const l of online) {
    const key = pushKey(l.pushCfg);
    if (!key) continue;
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(l);
  }
  if (!online.length) return status("电脑连上后可设置推送。");
  const row = (text, items, action, run) => {
    const hint = el("p", { class: "hint push-gap" }, text);
    if (!action) return hint;
    const button = el("button", { class: "btn setting-control", type: "button", "aria-label": `${action}：${pushNames(items)}`,
      onclick: (e) => busy(e.currentTarget, run || (() => enablePush(items, permission === "default"))) }, el("span", {}, action));
    return el("div", { class: "push-gap-row" }, hint, button);
  };
  const rows = [];
  if (permission === "default" && groups.size) {
    const items = groups.get(pushKey(cur()?.pushCfg)) || groups.values().next().value;
    rows.push(row(`允许通知后，接收${pushNames(items)}的提醒。`, items, "开启推送"));
  } else {
    for (const [key, items] of groups) {
      if (sub && subscriptionKey(sub) !== key) {
        rows.push(row(`${pushNames(items)} 使用另一组推送密钥。`, items, "切换来源"));
        continue;
      }
      const active = items.filter((l) => pushCurrent(l, sub));
      const missing = items.filter((l) => !active.includes(l));
      if (active.length) rows.push(row(`已开启来自「${pushNames(active)}」的通知`));
      const pending = active.filter((l) => pushReceipt(l)?.pending?.length);
      if (pending.length) rows.push(row(`旧推送地址待清理：${pushNames(pending)}`, pending, "重试清理",
        () => Promise.all(pending.map((l) => syncPush(l, true)))));
      for (const reason of new Set(missing.map((link) => link.pushCfg.reason))) {
        const affected = missing.filter((link) => link.pushCfg.reason === reason);
        const names = pushNames(affected);
        const retry = () => Promise.all(affected.map((link) => syncPush(link, true)));
        if (!sub) {
          rows.push(row(`在这台设备上接收「${names}」的通知`, affected, "开启通知"));
        } else if (reason === "preferences" || reason === "preferences-denied" || reason === "preferences-upgrade") {
          const hint = reason === "preferences-denied" ? "请先在电脑上允许这台设备修改通知选项" :
            reason === "preferences-upgrade" ? "请先更新电脑上的 Tether 再修改选项" : "刚改的选项还没确认保存";
          rows.push(row(`「${names}」的通知已开启，${hint}。`, affected, "重新保存", retry));
        } else if (reason === "unsupported-service") {
          rows.push(row(`「${names}」不支持这个浏览器的通知服务。请换个浏览器打开 Tether。`));
        } else if (reason === "invalid-subscription") {
          rows.push(row(`未能开启「${names}」的通知：浏览器提供的通知信息无效。`, affected, "重试开启", retry));
        } else if (reason === "save-failed") {
          rows.push(row(`「${names}」未能保存这台设备的通知设置。`, affected, "重试开启", retry));
        } else if (reason === "registration") {
          rows.push(row(`浏览器已允许通知，但「${names}」还没确认向这台设备发送提醒。`, affected, "重试开启", retry));
        } else if (reason) {
          rows.push(row(`${reason}：${names}`, affected, "重试", retry));
        } else {
          rows.push(row(`「${names}」的通知设置待更新`, affected, "更新设置", retry));
        }
      }
    }
  }
  const unavailable = online.filter((l) => l.pushCfg?.unavailable);
  for (const link of unavailable) {
    rows.push(row(`${link.pushCfg.reason || "无法读取推送设置"}：${pushNames([link])}`, [link], "重试", () => syncPush(link, true)));
  }
  if (!rows.length) return status(online.some((l) => !l.pushCfg) ? "正在读取电脑的推送设置…" : "在线电脑未开启推送服务。");
  box.replaceChildren(...rows);
}

function pushSection() {
  const boxes = PUSH_KINDS.map(([kind, label]) => {
    const box = el("input", { type: "checkbox", id: "push-" + kind });
    box.checked = !pushMute().includes(kind);
    box.addEventListener("change", () => {
      const off = PUSH_KINDS.map(([k]) => k).filter((k) => !document.getElementById("push-" + k)?.checked);
      localStorage.setItem(PUSH_MUTE_KEY, JSON.stringify(off));
      if (pushPermission() === "granted") {
        for (const l of links) if (pushKey(l.pushCfg)) void syncPush(l);
      }
    });
    return switchField(box, label, { class: "account-check" });
  });
  return el(
    "section",
    { id: "tools-push" },
    el("h2", {}, "推送提醒"),
    el("div", { id: "push-gaps", role: "status" }),
    el("div", { class: "push-checks" }, ...boxes),
  );
}

// --- routing ---------------------------------------------------------------

// takeNodeFragment: a push about a conversation opens #/at/<node>/<route>.
// A computer the page knows becomes the one it shows; the prefix leaves
// the address either way. True when the computer changed. A confirmation
// carries its computer in its own address and changes nothing.
function takeNodeFragment() {
  const m = location.hash.match(/^#\/at\/(dev_[A-Z2-7]{24})(\/.*)?$/);
  if (!m) return false;
  const cm = (m[2] || "").match(/^\/(confirm|notice)\/([^/]+)$/);
  if (cm) {
    history.replaceState(history.state, "", location.pathname + location.search + `#/${cm[1]}/${m[1]}/${cm[2]}`);
    return false;
  }
  let changed = false;
  if (state && state.nodes.some((n) => n.id === m[1]) && state.current !== m[1]) {
    state.current = m[1];
    save();
    if (cur()?.held) cur().retryNow();
    changed = true;
  }
  history.replaceState(history.state, "", location.pathname + location.search + "#" + (m[2] || "/"));
  return changed;
}

function route(hash = location.hash) {
  const h = hash.replace(/^#/, "").replace(/^\/at\/dev_[A-Z2-7]{24}(?=\/|$)/, "") || "/";
  const conv = parseConversation(h);
  if (conv) return { name: "conversation", host: conv.host, id: conv.id };
  const cm = h.match(/^\/confirm\/(?:(dev_[A-Z2-7]{24})\/)?(.+)$/);
  if (cm) return { name: "confirm", id: decodeURIComponent(cm[2]), node: cm[1] || "" };
  const nm = h.match(/^\/notice\/(?:(dev_[A-Z2-7]{24})\/)?([^/]+)$/);
  if (nm) {
    try {
      return { name: "notice", id: decodeURIComponent(nm[2]), node: nm[1] || "" };
    } catch {
      return { name: "list" };
    }
  }
  if (h === "/new") return { name: "new" };
  if (h === "/approvals") return { name: "approvals" };
  if (h === "/notices") return { name: "notices" };
  const tm = h.match(/^\/tools(?:\/([a-z]+))?$/);
  if (tm) return { name: "tools", tab: tm[1] || "" };
  if (h === "/devices") return { name: "tools", tab: "devices" };
  if (h === "/pair") return { name: "pair" };
  const sm = h.match(/^\/s\/(.+)$/);
  if (sm) {
    try {
      const id = decodeURIComponent(sm[1]);
      if (id) return { name: "share", id };
    } catch {
      return { name: "list" };
    }
  }
  return { name: "list" };
}

let current = null; // the open conversation view, if any
// acceptedComposerSend: text the box just sent, so a put-back of the same
// words does not refill the box while the send is still in flight or after.
const acceptedComposerSend = new Map();

function rememberAcceptedComposerSend(node, host, conversation, text) {
  if (!node || !conversation || !text) return;
  acceptedComposerSend.set(`${node}\t${host}\t${conversation}`, { text, at: Date.now() });
}

function forgetAcceptedComposerSend(node, host, conversation) {
  if (!node || !conversation) return;
  acceptedComposerSend.delete(`${node}\t${host}\t${conversation}`);
}

function matchesAcceptedComposerSend(node, conversation, text) {
  const hit = acceptedComposerSend.get(`${node}\tcursor\t${conversation}`);
  const trim = (text || "").trim();
  return !!(hit && hit.text && trim === hit.text && Date.now() - hit.at < 10 * 60 * 1000);
}

let shellPainted = false; // the first fill is not a tab swap
let routeRevision = 0;
let pendingLink = ""; // a pairing link waiting for confirmation
let pendingShare = ""; // a share link waiting for confirmation
let guestSession = null; // {share, device, sign, node, link, ended, info}
let guestView = null;

function render() {
  const revision = ++routeRevision;
  if (route().name !== "confirm" && route().name !== "notice") confirmReturn = location.hash && location.hash !== "#" ? location.hash : "#/";
  closeNodeMenu();
  renderNodeSwitch();
  showStatus();
  const r = route();
  if (pendingShare) {
    const shown = nav.show("share-confirm", { bare: true });
    view().dataset.page = "share-confirm";
    renderShareConfirm();
    animateRoute(shown.kept || shown.moved);
    view().focus({ preventScroll: true });
    return;
  }
  if (r.name === "share") {
    const shown = nav.show("share", { bare: true });
    view().dataset.page = "share";
    renderShareGuest(r.id);
    animateRoute(shown.kept || shown.moved);
    view().focus({ preventScroll: true });
    return;
  }
  if (r.name !== "tools") {
    closePlugins();
    unmountLogin();
  }
  const activeTab = r.name === "conversation" ? "list" : r.name === "notice" ? (noticeTabOn() ? "notices" : "list") : r.name;
  const previousTab = document.querySelector("#tabs a[aria-current=page]");
  for (const tab of document.querySelectorAll("#tabs a")) {
    if (tab.dataset.tab === activeTab) tab.setAttribute("aria-current", "page");
    else tab.removeAttribute("aria-current");
  }
  syncApprovalsTab();
  glideSelection(previousTab, document.querySelector("#tabs a[aria-current=page]"));
  if (current && (r.name !== "conversation" || r.id !== current.id || r.host !== current.host || current.link !== cur())) {
    // where the reader was, if he had scrolled up: opening it again within a few minutes goes back there (nav.js)
    nav.remember(readKey(current), nav.placeIn(current.thread.closest(".conversation-scroll"), [...current.thread.children]));
    current.link.unwatch(current.id);
    current.pics?.clear(true); // pictures are not kept with a draft
    current = null;
  }
  const paired = !!state && state.nodes.length > 0;
  const pairing = (origin === "relay" && !!pendingLink) || !paired || (origin === "relay" && r.name === "pair");
  if ((r.name === "approvals" && !approvalsPageOn()) || (r.name === "notices" && !noticeTabOn())) {
    nav.go("#/");
    return;
  }
  parkAttention();
  const page = pairing ? "pair" : !sign || !cur() ? "error" : r.name;
  // nav.js puts the layer for this page on show (#view is that layer from here on): a page above the list gets
  // a layer of its own and the list stays beneath it; on the way back the list that stands is the view again,
  // and is read again in place instead of being built. The tab bar follows the page (bare: it has none).
  const shown = nav.show(page, { key: listKey(), bare: page === "pair" || page === "error" || page === "conversation" });
  const fill = () => {
    // A View Transition callback can run after the next click. Never paint a stale route.
    if (revision !== routeRevision) return;
    view().dataset.page = page;
    diagnostics?.record("route");
    if (origin === "relay" && pendingLink) renderPairConfirm();
    else if (origin === "relay" && (!paired || r.name === "pair")) renderRelayPair();
    else if (!paired) renderPair();
    else if (!sign) renderNoKey();
    else if (!cur()) view().replaceChildren(el("h1", {}, "没有可连接的电脑"), el("p", { class: "hint" }, "这个页面记着的电脑都不能从这里连接。"), el("div", { class: "row mt-4" }, forgetButton()));
    else if (r.name === "conversation") renderConversation(r.host, r.id);
    else if (r.name === "confirm") renderConfirm(r);
    else if (r.name === "notice") renderNotice(r);
    else if (r.name === "notices") renderNotices();
    else if (r.name === "new") renderNew();
    else if (r.name === "approvals") mountApprovals(view());
    else if (r.name === "tools") renderTools(r.tab);
    else if (shown.kept) listAgain(cur());
    else renderList();
    if (!pairing && sign) {
      primeConfirms(cur());
      primeNotices(cur());
      // prime() defers reads while pairing, including on other computers.
      for (const l of links) {
        if (l.ready && !l.guest && !l.pushCfg && !l.pushTask) void syncPush(l);
      }
    }
    if (page !== "list" && nav.listView()) listAgain(cur());
    renderAttention();
  };
  const tabPage = ["list", "new", "approvals", "notices", "tools"].indexOf(page) >= 0;
  const canSwap = shellPainted && tabPage && !shown.moved && !shown.kept && !desktopLayout.matches;
  let usedVT = false;
  if (canSwap) usedVT = nav.swap(fill);
  else fill();
  shellPainted = true;
  animateRoute(shown.kept || shown.moved || usedVT);
  view().focus({ preventScroll: true });
}

// listKey names the list the page shows: the node on show and the host chosen. nav.js keeps one list beneath
// the page above it, and lets go of one that is of another node or host.
function listKey() {
  const l = cur();
  return l ? `${l.node.id || "-"}/${listHost}` : "";
}

// --- pairing ---------------------------------------------------------------

// noteText is a device note: one line, trimmed, at most 64 characters.
// Empty stays empty so the caller can apply its own default.
function noteText(value) {
  const s = String(value || "").replace(/[\u0000-\u001f\u007f]/g, "").trim();
  const chars = Array.from(s);
  return chars.length > 64 ? chars.slice(0, 64).join("") : s;
}

function renderPair() {
  const code = el("input", { id: "code", inputmode: "numeric", autocomplete: "one-time-code", maxlength: 8, pattern: "[0-9]{8}", required: true });
  const name = el("input", { id: "name", value: "手机", maxlength: "64", autocomplete: "off", autocapitalize: "off", spellcheck: "false", enterkeyhint: "done" });
  const err = el("p", { class: "form-error", role: "alert" });
  const submit = el("button", { class: "btn primary", type: "submit" }, "配对");
  const form = el(
    "form",
    {
      onsubmit: (e) => {
        e.preventDefault();
        err.textContent = "";
        const c = code.value.trim();
        if (!/^[0-9]{8}$/.test(c)) {
          code.setAttribute("aria-invalid", "true");
          err.textContent = "配对码是 8 位数字";
          return;
        }
        code.removeAttribute("aria-invalid");
        busy(submit, async () => {
          try {
            await pair(c, noteText(name.value) || "手机");
          } catch (ex) {
            err.textContent = ex.message;
            throw ex;
          }
          startLinks();
          if (!nav.go("#/")) render();
        });
      },
    },
    el("h1", {}, "配对这台设备"),
    el("p", { class: "hint" }, "在运行 Cursor 的电脑上执行 tether pair，把显示的 8 位配对码填到这里。配对码 5 分钟内有效、只能用一次。"),
    el("label", { for: "code" }, "配对码"),
    code,
    el("label", { for: "name" }, "备注"),
    name,
    el("p", { class: "hint" }, "显示成「备注（短号）」。留空记为「手机」。"),
    err,
    el("div", { class: "row mt-4" }, submit),
  );
  view().replaceChildren(form);
}

// renderRelayPair is the relay page's way in: scan the code on the
// computer with the page's own camera, or paste its link (the iOS shell has
// a scan button of its own, put next to the box below).
function renderRelayPair() {
  const text = el("textarea", { id: "pair-link", placeholder: "https://…/#pair=…", autocapitalize: "off", spellcheck: "false" });
  const err = el("p", { class: "form-error", role: "alert" });
  const inShell = document.documentElement.hasAttribute("data-tether-shell");
  const next = el("button", { class: inShell ? "btn primary" : "btn", type: "submit" }, "继续");
  const scanError = el("p", { class: "form-error", id: "scan-error", role: "alert" });
  const scan = inShell ? null : el("button", { class: "btn primary scan-button", type: "button", id: "scan-pair" }, uiIcon("scan"), "扫码配对");
  const paired = !!state && state.nodes.length > 0;
  const note = paired ? null : el("input", { id: "pair-note", value: pairNote || "手机", maxlength: "64", autocomplete: "off", autocapitalize: "off", spellcheck: "false", enterkeyhint: "done" });
  const keepNote = () => {
    if (note) pairNote = noteText(note.value) || "手机";
  };
  scan?.addEventListener("click", async () => {
    scanError.textContent = "";
    scan.disabled = true;
    try {
      const link = await scanForLink(pairingLinkOnly(parsePairLink));
      if (link) {
        keepNote();
        pendingLink = link.trim(); // the same way on as a pasted link: the confirmation page
        render();
      }
    } catch (ex) {
      scanError.textContent = cameraErrorText(ex);
    } finally {
      scan.disabled = false;
    }
  });
  view().replaceChildren(
    el(
      "form",
      {
        onsubmit: (e) => {
          e.preventDefault();
          err.textContent = "";
          try {
            parsePairLink(text.value);
          } catch (ex) {
            text.setAttribute("aria-invalid", "true");
            err.textContent = ex.message;
            return;
          }
          keepNote();
          pendingLink = text.value.trim();
          render();
        },
      },
      el("h1", {}, paired ? "添加电脑" : "配对这台设备"),
      ...(inShell
        ? [
            el("p", { class: "hint" }, "在运行 Cursor 的电脑上执行 tether pair，用手机相机扫描终端里的二维码，会打开配对页。"),
            el("p", { class: "hint" }, "主屏上的 tether 与浏览器不共用存储时，把终端里的配对链接复制下来，粘贴到这里。"),
          ]
        : [el("p", { class: "hint" }, "在运行 Cursor 的电脑上执行 tether pair，点下面的按钮，把相机对准终端里的二维码。"), scan, scanError, el("p", { class: "hint scan-or" }, "或者把终端里的配对链接复制下来，粘贴到这里。")]),
      el("label", { for: "pair-link" }, "粘贴配对链接"),
      text,
      ...(note ? [el("label", { for: "pair-note" }, "备注"), note, el("p", { class: "hint" }, "显示成「备注（短号）」。留空记为「手机」。")] : []),
      err,
      el("div", { class: "row mt-4" }, next, paired ? el("a", { class: "btn", href: "#/" }, "返回") : null),
    ),
    ...(passkeysAvailable() ? [passkeyPairBlock(paired)] : []),
  );
}

// passkeyPairBlock is the pairing page's way in with a passkey.
function passkeyPairBlock(paired) {
  const err = el("p", { class: "form-error", role: "alert" });
  const name = paired ? null : el("input", { id: "passkey-name", value: "手机", maxlength: "64", autocomplete: "off", autocapitalize: "off", spellcheck: "false", enterkeyhint: "done", "aria-label": "备注" });
  const go = el("button", {
    class: "btn",
    type: "button",
    id: "passkey-pair",
    onclick: (e) =>
      busy(e.currentTarget, async () => {
        err.textContent = "";
        try {
          let made = null;
          if (!state) {
            made = prepared || (await keys.makeDevice(""));
            prepared = made;
            made.device.name = noteText(name && name.value) || "手机";
          }
          const n = await pairWithPasskey(made);
          toast(`已用通行密钥配上 ${n} 台电脑`);
          if (!nav.go("#/")) render();
        } catch (ex) {
          err.textContent = ex.message;
          throw ex;
        }
      }),
  }, "用通行密钥配对");
  return el(
    "section",
    { class: "pair-passkey mt-4" },
    el("h2", {}, "用通行密钥"),
    el("p", { class: "hint" }, "登记过通行密钥的话，不用链接：过一次面容，配上所有认这把通行密钥的电脑。"),
    ...(name ? [el("label", { for: "passkey-name" }, "备注"), name] : []),
    err,
    el("div", { class: "row mt-4" }, go),
  );
}

let prepared = null; // a device made for the confirmation page, kept once confirmed
let pairNote = ""; // the note typed on the relay page, carried onto the confirmation page

function renderPairConfirm() {
  let p;
  const again = (label) =>
    el("button", { class: "btn", type: "button", onclick: () => { pendingLink = ""; if (!nav.go("#/pair")) render(); } }, label);
  try {
    p = parsePairLink(pendingLink);
  } catch (e) {
    view().replaceChildren(el("h1", {}, "配对链接无效"), el("p", { class: "form-error", role: "alert" }, e.message), el("div", { class: "row mt-4" }, again("粘贴配对链接")));
    return;
  }
  if (p.expiry * 1000 <= Date.now()) {
    view().replaceChildren(
      el("h1", {}, "配对链接已过期"),
      el("p", { class: "hint", id: "pair-expired" }, "配对链接只在 5 分钟内有效。在电脑上重新运行 tether pair，再扫一次码或粘贴新的链接。"),
      el("div", { class: "row mt-4" }, again("粘贴新的链接")),
    );
    return;
  }
  const err = el("p", { class: "form-error", role: "alert" });
  const note = el("p", { class: "hint", id: "key-note" }, "正在检查这个浏览器能否保管不可导出的密钥…");
  const name = state ? null : el("input", { id: "name", value: pairNote || "手机", maxlength: "64", autocomplete: "off", autocapitalize: "off", spellcheck: "false", enterkeyhint: "done" });
  const ok = el("button", { class: "btn primary", type: "button", disabled: true }, "确认配对");
  const cancel = el("button", { class: "btn", type: "button", onclick: () => { pendingLink = ""; if (!nav.go("#/")) render(); } }, "取消");
  const keyNote = (storage) =>
    storage === "non-exportable"
      ? "本机私钥由浏览器保管、不可导出：页面脚本也读不出它。"
      : "这个浏览器不支持不可导出的密钥：私钥将存在本页的存储里，页面上的脚本能读到它。仍可配对；电脑上的设备列表会把这台设备标为「可导出」。";
  view().replaceChildren(
    el("h1", {}, `配对 ${p.name}？`),
    el("p", { class: "fingerprint" }, "指纹 ", el("span", { class: "mono", id: "fingerprint" }, fingerprint(p.key))),
    el("p", { class: "hint" }, "与电脑终端上显示的指纹逐字核对，一致再确认；不一致说明有人冒充这台电脑，请取消。"),
    ...(name
      ? [el("label", { for: "name" }, "备注"), name, el("p", { class: "hint" }, "显示成「备注（短号）」。留空记为「手机」。")]
      : [el("p", { class: "hint mono" }, knownDevice(state.device.id) ? `${deviceLabel(knownDevice(state.device.id))} · ${state.device.id}` : `以本机设备配对：${state.device.name || "设备"} · ${state.device.id}`)]),
    note,
    err,
    el("div", { class: "row mt-4" }, ok, cancel),
  );
  const ready = (storage) => {
    note.textContent = keyNote(storage);
    note.dataset.storage = storage;
    ok.disabled = false;
  };
  if (state) ready(state.device.key_storage);
  else
    (prepared ? Promise.resolve(prepared) : keys.makeDevice("")).then((made) => {
      prepared = made;
      if (view().contains(note)) ready(made.device.key_storage);
    });
  ok.addEventListener("click", () =>
    busy(ok, async () => {
      err.textContent = "";
      if (p.expiry * 1000 <= Date.now()) {
        render();
        throw new Error("配对链接已过期");
      }
      if (prepared && !state) {
        const chosen = noteText(name && name.value) || "手机";
        prepared.device.name = chosen;
        pairNote = chosen;
      }
      try {
        await pairThroughRelay(p, prepared);
      } catch (ex) {
        err.textContent = ex.message;
        throw ex;
      }
      prepared = null;
      pairNote = "";
      pendingLink = "";
      toast(`已配对 ${p.name}`);
      if (!nav.go("#/")) render();
    }),
  );
}

function renderShareConfirm() {
  let p;
  const again = (label) =>
    el("button", { class: "btn", type: "button", onclick: () => { pendingShare = ""; if (!nav.go("#/")) render(); } }, label);
  try {
    p = parseShareLink(pendingShare);
  } catch (e) {
    view().replaceChildren(el("h1", {}, "分享链接无效"), el("p", { class: "form-error", role: "alert" }, e.message), el("div", { class: "row mt-4" }, again("粘贴分享链接")));
    return;
  }
  const err = el("p", { class: "form-error", role: "alert" });
  const note = el("p", { class: "hint", id: "key-note" }, "正在检查这个浏览器能否保管不可导出的密钥…");
  const ok = el("button", { class: "btn primary", type: "button", id: "share-confirm", disabled: true }, "打开");
  const cancel = el("button", { class: "btn", type: "button", onclick: () => { pendingShare = ""; if (!nav.go("#/")) render(); } }, "取消");
  const keyNote = (storage) =>
    storage === "non-exportable"
      ? "本机私钥由浏览器保管、不可导出：页面脚本也读不出它。"
      : "这个浏览器不支持不可导出的密钥：私钥将存在本页的存储里，页面上的脚本能读到它。";
  const when = p.expiry ? new Date(p.expiry * 1000).toLocaleString() : "直到撤销";
  const modeLabel = p.mode === "send" ? "可发送" : p.mode === "approve" ? "需批准" : p.mode === "read" ? "只读" : "";
  view().replaceChildren(
    el("h1", {}, `打开 ${p.name} 分享的对话？`),
    el("p", { class: "fingerprint" }, "指纹 ", el("span", { class: "mono", id: "fingerprint" }, fingerprint(p.key))),
    el("p", { class: "hint" }, "这是别人分享给你的一条对话。与电脑上显示的指纹逐字核对，一致再打开。"),
    modeLabel ? el("p", { class: "hint", id: "share-mode" }, `权限：${modeLabel}`) : null,
    el("p", { class: "hint", id: "share-expiry" }, `有效期：${when}`),
    note,
    err,
    el("div", { class: "row mt-4" }, ok, cancel),
  );
  const ready = (storage) => {
    note.textContent = keyNote(storage);
    note.dataset.storage = storage;
    ok.disabled = false;
  };
  keys.makeDevice("访客").then((made) => {
    preparedShare = made;
    if (view().contains(note)) ready(made.device.key_storage);
  });
  ok.addEventListener("click", () =>
    busy(ok, async () => {
      err.textContent = "";
      try {
        await joinShareThroughRelay(p, preparedShare);
      } catch (ex) {
        err.textContent = ex.message;
        throw ex;
      }
    }),
  );
}

let preparedShare = null;

async function joinShareThroughRelay(p, made) {
  if (!made) made = await keys.makeDevice("访客");
  made.device.name = made.device.name || "访客";
  await keys.keepShare(p.share, made);
  const signFn = await keys.signerShare(p.share, made.device);
  try {
    await relayPairing(p.node, p.key, (h2) => shareProof(p.share, p.secret, h2, unb64(made.device.pk)), { device: made.device, sign: signFn });
  } catch (err) {
    throw new Error(pairErrorText(err.cause || err, err.received));
  }
  const node = { id: p.node, pub: p.keyB64, name: p.name, url: location.origin, via: "relay" };
  if (!state) {
    state = { device: made.device, nodes: [], current: "", shares: [] };
  }
  store.addShare(state, { id: p.share, node: p.node, pub: p.keyB64, name: p.name, host: "", mode: p.mode || "", expires: p.expiry || 0, device: made.device });
  save();
  guestSession = { share: p.share, device: made.device, sign: signFn, node, ended: false };
  guestSession.link = new Link(node, { guest: { device: made.device, sign: signFn, share: p.share } });
  pendingShare = "";
  preparedShare = null;
  nav.go("#/s/" + encodeURIComponent(p.share));
}

function paintGuestEnded() {
  const ended = $("share-ended");
  if (!ended) return false;
  ended.hidden = false;
  const meta = document.querySelector("#view .share-meta");
  if (meta) meta.textContent = "分享的对话 · 已结束";
  const pending = $("share-pending");
  if (pending) pending.textContent = "";
  const text = $("share-msg");
  if (text) {
    text.readOnly = true;
    text.placeholder = "";
    text.setAttribute("aria-describedby", "share-ended");
    if (text.value) ended.textContent = "未发送的草稿仍可复制。";
    else text.closest(".composer").hidden = true;
  }
  const send = $("share-send");
  if (send) {
    send.hidden = true;
    send.disabled = true;
    delete send.dataset.state;
  }
  return true;
}

function endGuest(forget) {
  const id = guestSession && guestSession.share;
  if (guestSession) guestSession.ended = true;
  guestView = null;
  if (forget && state && id) {
    store.removeShare(state, id);
    save();
  }
  if (paintGuestEnded()) return;
  if (route().name === "share") render();
}

function applyGuestPage(info, page) {
  if (!guestView) return;
  if (info) guestSession.info = info;
  const title = (info && info.title) || (page && page.title) || "分享的对话";
  const h1 = guestView.querySelector("h1");
  if (h1) h1.textContent = title;
  const meta = guestView.querySelector(".share-meta");
  if (meta && info) {
    const mode = info.mode === "send" ? "可发送" : info.mode === "approve" ? "需批准" : "只读";
    const until = info.expires_at ? "到 " + new Date(info.expires_at * 1000).toLocaleString() + " 为止" : "直到撤销";
    meta.textContent = `分享的对话 · ${mode} · ${until}`;
  }
  if (state && guestSession && info) {
    const row = (state.shares || []).find((s) => s.id === guestSession.share);
    if (row) {
      if (info.host) row.host = info.host;
      if (info.mode) row.mode = info.mode;
      if (info.expires_at) row.expires = info.expires_at;
      save();
    }
  }
  const thread = guestView.querySelector(".thread");
  if (thread && page && Array.isArray(page.bubbles)) {
    thread.replaceChildren(...groupNodes(page.bubbles, (info && info.host) || "cursor"));
  }
  const composer = guestView.querySelector(".composer");
  if (composer && info) composer.hidden = info.mode !== "send" && info.mode !== "approve";
}

function shareEndedView() {
  view().replaceChildren(el("h1", {}, "分享已结束"), el("p", { class: "hint", id: "share-ended" }, "这条分享已经撤销或过期。"));
  guestView = view();
}

let restoringShare = "";

async function restoreGuest(row) {
  if (!row || !row.device || !row.node || !row.pub) throw new Error("no share");
  const signFn = await keys.signerShare(row.id, row.device);
  const node = { id: row.node, pub: row.pub, name: row.name || "", url: location.origin, via: "relay" };
  guestSession = { share: row.id, device: row.device, sign: signFn, node, ended: false, info: { host: row.host, mode: row.mode, expires_at: row.expires } };
  guestSession.link = new Link(node, { guest: { device: row.device, sign: signFn, share: row.id } });
}

function renderShareGuest(id) {
  if (guestSession && guestSession.share === id && guestSession.ended) {
    shareEndedView();
    return;
  }
  if (!guestSession || guestSession.share !== id) {
    const row = (state && state.shares || []).find((s) => s.id === id && s.device);
    if (!row) {
      shareEndedView();
      return;
    }
    view().replaceChildren(el("h1", {}, "正在打开分享…"), el("p", { class: "hint" }, "正在连上电脑…"));
    if (restoringShare === id) return;
    restoringShare = id;
    restoreGuest(row)
      .then(() => {
        if (route().name === "share" && route().id === id) render();
      })
      .catch(() => {
        shareEndedView();
      })
      .finally(() => {
        if (restoringShare === id) restoringShare = "";
      });
    return;
  }
  const session = guestSession;
  const info = session.info || {};
  const mode = info.mode === "send" ? "可发送" : info.mode === "approve" ? "需批准" : info.mode ? "只读" : "";
  const text = el("textarea", { id: "share-msg", rows: 1, placeholder: info.mode === "approve" ? "发给主人批准…" : "消息" });
  const send = el("button", { class: "btn primary share-send", type: "button", id: "share-send" }, "发送");
  const pending = el("p", { class: "hint", id: "share-pending", role: "status" });
  const ended = el("p", { class: "hint", id: "share-ended", role: "status", hidden: true }, "分享已结束");
  const thread = el("div", { class: "thread" });
  const composer = el("div", { class: "composer lean" }, el("label", { for: "share-msg" }, "消息"), text, el("div", { class: "row" }, send));
  composer.hidden = info.mode !== "send" && info.mode !== "approve";
  send.addEventListener("click", () => {
    if (session.ended) return;
    return busy(send, async () => {
      const body = text.value.trim();
      if (!body) return;
      try {
        const r = await session.link.call("share.send", { text: body });
        if (session.ended) return;
        text.value = "";
        if (r && r.queued) {
          pending.textContent = `已排队，第 ${r.position} 位`;
        } else if (r && r.pending) {
          pending.textContent = "等待批准";
        } else toast("已发送");
        const page = await session.link.call("share.read", { limit: 40 });
        if (guestSession === session) applyGuestPage(session.info, page);
      } catch (e) {
        if (e && (e.code === "unauthorized" || conn.notConnected(e))) {
          if (guestSession === session) endGuest(true);
          return; // The ended view already announces the result and keeps the draft.
        }
        throw e;
      }
    }).finally(() => {
      if (guestSession === session && session.ended) paintGuestEnded();
    });
  });
  view().replaceChildren(
    el("div", { class: "head conv-head share-guest-head" }, el("div", { class: "conv-title" }, el("h1", {}, info.title || "分享的对话"), el("p", { class: "conv-sub share-meta" }, mode ? `分享的对话 · ${mode}` : "分享的对话"))),
    el("div", { class: "conversation-scroll" }, thread),
    ended,
    pending,
    composer,
  );
  guestView = view();
  const link = guestSession.link;
  if (link.ready) {
    Promise.all([link.call("share.info", {}), link.call("share.read", { limit: 40 })])
      .then(([inf, page]) => applyGuestPage(inf, page))
      .catch((e) => {
        if (e && e.code === "unauthorized") endGuest(true);
      });
  }
}

async function refreshShares(link) {
  if (!link || link.guest || link.shareDenied) return;
  try {
    const list = await guardedCall(link, "share.list", {}, false);
    link.shares = Array.isArray(list) ? list : [];
  } catch (e) {
    if (e && e.code === "unauthorized") {
      link.shareDenied = true;
      link.shares = [];
    }
  }
  paintShareMark();
}

// paintListShares marks the list's rows that are shared, in place: the
// shares come after the list, and reading the list again for them is a
// second conversations.list on every connection.
function paintListShares(link) {
  for (const li of document.querySelectorAll("#conv-list li[data-conversation]")) {
    const [host, id] = li.dataset.conversation.split("\0");
    const sm = li.querySelector(".share-mark");
    if (sm) sm.hidden = !(link.shares || []).some((s) => s.conversation === id && (!s.host || s.host === host));
  }
}

function paintShareMark() {
  const mark = $("share-mark");
  if (!mark || !current) return;
  const shares = current.link.shares || [];
  mark.hidden = !shares.some((s) => s.conversation === current.id && (!s.host || s.host === current.host));
  const open = $("share-open");
  if (!open) return;
  open.toggleAttribute("data-shared", !mark.hidden);
  open.setAttribute("aria-label", mark.hidden ? "分享" : "分享（已分享）");
}

function shareButton(link, host, id) {
  const button = iconButton(el("button", { class: "btn share-open", type: "button", id: "share-open", onclick: () => openShareSheet(link, host, id) }), "share", "分享");
  button.append(el("span", { class: "share-mark", id: "share-mark", hidden: true, "aria-hidden": "true" }));
  return button;
}

function shareSelect(id, label, options, value) {
  const select = menuSelect({ id, "aria-label": label });
  for (const [v, lab] of options) select.append(el("option", { value: v }, lab));
  select.value = value;
  return select;
}

// openShareSheet is the share dialog: the shares of this conversation still
// in force, and a form for a new link (shown once, with a copy button).
function openShareSheet(link, host, id) {
  if (document.querySelector("dialog[open]")) return;
  const hist = shareSelect("share-history", "历史", [["10", "最近 10 条"], ["30", "最近 30 条"], ["50", "最近 50 条"], ["all", "全部"], ["none", "不带历史"], ["custom", "自定义"]], "30");
  const histN = el("input", { id: "share-history-n", type: "number", min: "1", max: "10000", hidden: true, "aria-label": "条数" });
  hist.addEventListener("change", () => { histN.hidden = hist.value !== "custom"; });
  const modeSel = shareSelect("share-mode", "权限", [["read", "只读"], ["approve", "需批准"], ["send", "可发送"]], "read");
  const expSel = shareSelect("share-expires", "有效期", [["1h", "1 小时"], ["24h", "24 小时"], ["7d", "7 天"], ["never", "直到撤销"]], "24h");
  const warn = el("p", { class: "hint", id: "share-warn" });
  const setWarn = () => {
    warn.textContent = modeSel.value === "read" ? "拿到链接的人能看这条对话。" : "拿到链接的人能看这条对话，并让 agent 执行他发的消息。";
    if (modeSel.value !== "read" && ["cursor", "kiro", "dsh"].includes(host)) warn.textContent += "访客消息也会沿用这条对话的执行权限。";
  };
  setWarn();
  modeSel.addEventListener("change", setWarn);
  const active = el("ul", { class: "share-active", id: "share-active" });
  const paintActive = () => {
    const rows = (link.shares || []).filter((s) => s.conversation === id && (!s.host || s.host === host));
    active.hidden = !rows.length;
    active.replaceChildren(...rows.map((s) => {
      const when = s.expires_at ? new Date(s.expires_at * 1000).toLocaleString([], { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" }) + " 到期" : "直到撤销";
      const mode = s.mode === "send" ? "可发送" : s.mode === "approve" ? "需批准" : "只读";
      return el("li", {},
        el("span", {}, `${mode} · ${when} · ${s.guests || 0} 位访客`),
        el("button", { class: "btn small danger", type: "button", onclick: (e) => busy(e.currentTarget, async () => {
          await link.call("share.revoke", { id: s.id });
          await refreshShares(link);
          paintActive();
          toast("已撤销");
        }) }, "撤销"));
    }));
  };
  const created = el("p", { class: "mono", id: "share-link" });
  const copy = iconButton(el("button", { class: "btn", type: "button", id: "share-copy" }), "copy", "复制链接");
  const result = el("div", { class: "share-result", hidden: true }, created, copy);
  const waitNote = el("p", { class: "hint", id: "share-wait", hidden: true }, "已发到手机等你批准");
  const waitApprove = el("button", { class: "btn primary small", type: "button", id: "share-wait-approve", hidden: true, "data-needs-node": true }, "批准");
  const waitReject = el("button", { class: "btn small", type: "button", id: "share-wait-reject", hidden: true, "data-needs-node": true }, "拒绝");
  const waitBox = el("div", { id: "share-wait-box" }, waitNote, el("div", { class: "row" }, waitApprove, waitReject));
  const hideWait = () => { waitNote.hidden = true; waitApprove.hidden = true; waitReject.hidden = true; };
  copy.addEventListener("click", async () => {
    const ok = await writeClipboard(created.textContent);
    if (ok) toast("已复制到剪贴板");
    else toast("复制失败", "error");
  });
  const make = el("button", { class: "btn primary", type: "button", id: "share-create" }, "创建链接");
  make.addEventListener("click", () =>
    busy(make, async () => {
      const history = hist.value === "custom" ? Number(histN.value) : hist.value;
      hideWait();
      let r;
      try {
        r = await callManaged(link, "share.create", { host, conversation: id, history, mode: modeSel.value, expires: expSel.value }, (pending) => {
          waitNote.textContent = "已发到手机等你批准";
          waitNote.hidden = false;
          waitApprove.hidden = false;
          waitReject.hidden = false;
          const answer = (result, btn) => (e) => busy(btn, async () => {
            await link.call("confirm.answer", { id: pending.confirm_id, result });
          });
          waitApprove.onclick = answer("approve", waitApprove);
          waitReject.onclick = answer("reject", waitReject);
        });
      } catch (e) {
        waitNote.textContent = e && (e.message === "已拒绝" || e.message === "已过期") ? e.message : "已发到手机等你批准";
        waitNote.hidden = false;
        waitApprove.hidden = true;
        waitReject.hidden = true;
        throw e;
      }
      hideWait();
      created.textContent = r.link || "";
      result.hidden = !created.textContent;
      await refreshShares(link);
      paintActive();
      toast("链接已创建，只显示这一次");
    }),
  );
  const close = el("button", { class: "btn", type: "button", id: "share-close" }, "关闭");
  const field = (label, ...controls) => el("label", { class: "share-field" }, el("span", {}, label), ...controls);
  const dialog = el("dialog", { id: "share-sheet", class: "local-dialog share-dialog", "aria-labelledby": "share-title" },
    el("h2", { id: "share-title" }, "分享这条对话"),
    active,
    el("div", { class: "share-form" }, field("历史", hist, histN), field("权限", modeSel), field("有效期", expSel)),
    warn,
    waitBox,
    result,
    el("div", { class: "dialog-actions" }, close, make));
  close.addEventListener("click", () => closeLocalDialog(dialog, "cancel"));
  dialog.addEventListener("cancel", (e) => { e.preventDefault(); closeLocalDialog(dialog, "cancel"); });
  dialog.addEventListener("close", () => dialog.remove());
  window.addEventListener("hashchange", () => { if (dialog.open) closeLocalDialog(dialog, "cancel"); }, { once: true });
  paintActive();
  document.body.append(dialog);
  dialog.showModal();
  close.focus({ preventScroll: true });
  refreshShares(link).then(() => { if (dialog.isConnected) paintActive(); });
}

function shareToolsSection(link) {
  const box = el("ul", { class: "list", id: "tools-shares-list" });
  const paint = (list) => {
    const rows = list || [];
    if (!rows.length) {
      box.replaceChildren(el("li", { class: "empty" }, "没有生效的分享"));
      return;
    }
    box.replaceChildren(...rows.map((s) => {
      const when = s.expires_at ? new Date(s.expires_at * 1000).toLocaleString() : "直到撤销";
      const mode = s.mode === "send" ? "可发送" : s.mode === "approve" ? "需批准" : "只读";
      return el("li", { class: "share-item", "data-share": s.id },
        el("div", { class: "share-item-copy" },
          el("p", { class: "share-item-title" }, `${hostOf(s.host).label} · ${mode}`),
          el("p", { class: "hint share-item-meta" }, `${when} · ${s.guests || 0} 位访客`),
        ),
        el("button", { class: "btn small danger", type: "button", "data-share-revoke": s.id, onclick: (e) => busy(e.currentTarget, async () => {
          await link.call("share.revoke", { id: s.id });
          await refreshShares(link);
          paint(link.shares);
          toast("已撤销");
        }) }, "撤销"));
    }));
  };
  paint(link.shares);
  refreshShares(link).then(() => paint(link.shares));
  return el("section", { id: "tools-shares" }, el("h2", {}, "分享"), el("p", { class: "hint" }, "生效中的分享。链接只在创建时显示一次；忘了就撤销再建。"), box);
}

function renderNoKey() {
  view().replaceChildren(
    el("h1", {}, "找不到本机密钥"),
    el("p", { class: "form-error", role: "alert" }, keyProblem),
    el("div", { class: "row mt-4" }, forgetButton()),
  );
}

function forgetButton(label = "删除本机密钥", cls = "btn danger") {
  return el("button", {
    class: cls,
    type: "button",
    onclick: async () => {
      if (!await askConfirm("删除这台设备上的密钥？之后要重新配对。要让电脑不再接受这台设备，在电脑上运行 tether devices revoke 加下面显示的设备 ID。")) return;
      for (const l of [...links]) dropLink(l);
      store.clear(localStorage);
      await dropImages();
      await keys.forget();
      location.reload();
    },
  }, label);
}

// --- conversation list -----------------------------------------------------

let listTimer = 0;
let listTicket = 0;

// The list on show: one host, or "active" for conversations touched inside
// the recent window, across every host. Kept on this device. The visible
// name of that filter is 最近.
const HOST_KEY = "tether.ui.host";
function listViews() {
  return ["active", ...HOST_IDS];
}
function savedHost() {
  try {
    const v = localStorage.getItem(HOST_KEY);
    if (listViews().includes(v)) return v;
    if (v === "notices") localStorage.setItem(HOST_KEY, "cursor");
  } catch {
    // storage unavailable: Cursor
  }
  return "cursor";
}
let listHost = savedHost();

function setListHost(id) {
  listHost = listViews().includes(id) ? id : "cursor";
  nav.setListKey(listKey());
  try {
    localStorage.setItem(HOST_KEY, listHost);
  } catch {
    // the choice then lasts until the page is closed
  }
}

// What the page counted of each host's conversations, per link, for a node
// too old to give its own counts (hosts): how many work and how many wait
// for an answer in the list it last loaded on this page ({host: {generating,
// asking}}).
const hostWork = new WeakMap();
function noteHostWork(link, host, rows) {
  if (!link) return;
  const known = hostWork.get(link) || {};
  if (rows) known[host] = hostCounts(rows, host);
  else known[host] = null;
  hostWork.set(link, known);
  paintHostMarks(link);
}

// hostCountsOf is what the host tabs say of a link's node. Asking and
// generating stay the node's own counts when it gave them. A list this page
// loaded adds the finished conversations not opened since they changed.
// From an older node, which gives no counts, the list is the whole number.
function hostCountsOf(link) {
  if (!link) return {};
  const fromNode = link.hosts || store.hostsOf(knownStatus(link).status?.hosts);
  const listed = hostWork.get(link) || {};
  const out = {};
  for (const id of HOST_IDS) {
    const node = fromNode && fromNode[id] ? fromNode[id] : null;
    const list = Object.hasOwn(listed, id) ? listed[id] : hostCounts(cachedList(link, id), id);
    if (!node && !list) continue;
    const asking = Number((node || list).asking) || 0;
    const done = Number(list?.done) || 0;
    out[id] = { generating: Number((node || list).generating) || 0, asking, done, attention: asking + done };
  }
  return out;
}

// paintHostMarks shows the mark on each host's tab from those counts. The
// counts reach the tabs here and nowhere else. The active tab is a filter,
// not a host, and carries no mark of its own.
function paintHostMarks(link, box = $("list-hosts")) {
  if (!box) return;
  const known = hostCountsOf(link);
  for (const tab of box.querySelectorAll(".host-segment")) {
    const id = tab.dataset.host;
    if (!HOST_IDS.includes(id)) {
      tab.querySelector(":scope > .host-mark")?.remove();
      continue;
    }
    hostMark(tab, known[id]);
  }
  syncHostSelection(box, false);
}

const LIST_LABEL = { active: "最近" };

// updateHostScrollFade marks whether a horizontal host tab bar still has
// tabs scrolled past its left or right edge so CSS can fade the edge and
// show a subtle scroll cue instead of cutting a label mid-word.
function updateHostScrollFade(box) {
  if (!box) return;
  const shell = box.parentElement && box.parentElement.classList.contains("list-hosts-shell") ? box.parentElement : box;
  const left = box.scrollLeft > 2;
  const right = box.scrollLeft + box.clientWidth < box.scrollWidth - 2;
  box.toggleAttribute("data-overflow-left", left);
  box.toggleAttribute("data-overflow-right", right);
  if (shell !== box) {
    shell.toggleAttribute("data-overflow-left", left);
    shell.toggleAttribute("data-overflow-right", right);
    // Leave the scroll cue visible, not a few letters of the adjacent host.
    // Keep the segment in flow so swiping or moving radio focus can reveal it.
    if (box.classList.contains("tone-segmented") && box.clientWidth) {
      const start = box.scrollLeft + (left ? 24 : 0);
      const end = box.scrollLeft + box.clientWidth - (right ? 24 : 0);
      for (const tab of box.querySelectorAll(".host-segment")) {
        const x = tab.offsetLeft;
        tab.toggleAttribute("data-clipped", x < start - 1 || x + tab.offsetWidth > end + 1);
      }
    }
  }
}

// listHostControl is the list's host choice: the same segments as a new
// conversation, with 最近 first. Arrow keys move the choice; the list is
// built again, and the focus stays on the segment that is there now.
function listHostControl(link) {
  const box = el("fieldset", { id: "list-hosts", class: "launch-host list-hosts" }, el("legend", { class: "visually-hidden" }, "列表"));
  for (const id of listViews()) {
    const radio = el("input", { type: "radio", name: "list-host", value: id, "data-host": id, checked: id === listHost });
    radio.addEventListener("change", () => {
      if (radio.checked) chooseHost(id);
    });
    box.append(el("label", { class: "host-segment", "data-host": id }, radio, el("span", {}, LIST_LABEL[id] || hostOf(id).label)));
  }
  const shell = el("div", { class: "list-hosts-shell" },
    box,
    el("span", { class: "list-hosts-cue left", "aria-hidden": "true" }, "‹"),
    el("span", { class: "list-hosts-cue right", "aria-hidden": "true" }, "›"),
  );
  // the box has no size while its layer is hidden, and its segments change width once the font is in
  if (typeof ResizeObserver === "function") {
    const sized = new ResizeObserver((entries) => {
      if (!box.isConnected) return sized.disconnect();
      syncHostSelection(box, false);
      if (!toneEnabled() || !box.clientWidth) return;
      const selected = box.querySelector("input:checked")?.closest(".host-segment[data-clipped]");
      if (!selected) return;
      const centre = selected.offsetLeft + selected.offsetWidth / 2 - box.scrollLeft;
      if (entries.some(entry => entry.target === box) || (centre > 0 && centre < box.clientWidth)) {
        revealHostSegment(box, selected);
      }
    });
    sized.observe(box);
    for (const tab of box.querySelectorAll(".host-segment")) sized.observe(tab);
  }
  paintHostMarks(link, box);
  box.addEventListener("scroll", () => updateHostScrollFade(box), { passive: true });
  box.addEventListener("pointerdown", () => markHostPointer(box));
  box.addEventListener("keydown", (e) => {
    const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1, Home: "start", End: "end" };
    if (!(e.key in step)) return;
    const inputs = [...box.querySelectorAll("input")];
    const at = inputs.indexOf(document.activeElement);
    if (at < 0) return;
    e.preventDefault();
    const to = step[e.key] === "start" ? 0 : step[e.key] === "end" ? inputs.length - 1 : (at + step[e.key] + inputs.length) % inputs.length;
    if (to === at) return;
    inputs[to].checked = true;
    inputs[to].dispatchEvent(new Event("change", { bubbles: true }));
    inputs[to].focus({ preventScroll: true });
  });
  return shell;
}

function syncHostSelection(box, moved) {
  const checked = box?.querySelector("input:checked");
  const seg = checked ? checked.closest(".host-segment") : null;
  updateHostScrollFade(box);
  if (!seg || !seg.offsetWidth) return;
  const first = !box.dataset.selectedHost;
  box.dataset.selectedHost = checked.value;
  // the checked name is shown whole, clear of the faded edge; a later repaint does not undo a swipe along the tabs
  if (moved || first) {
    revealHostSegment(box, seg);
    requestAnimationFrame(() => updateHostScrollFade(box));
  }
}

// revealHostSegment scrolls a host tab bar so seg sits inside it, past the
// 36px the edge fade covers (style.css .list-hosts mask).
function revealHostSegment(box, seg) {
  const edge = 36;
  const start = seg.offsetLeft;
  const end = start + seg.offsetWidth;
  const max = Math.max(0, box.scrollWidth - box.clientWidth);
  let to = box.scrollLeft;
  if (start - edge < to) to = Math.max(0, start - edge);
  else if (end + edge > to + box.clientWidth) to = Math.min(max, end + edge - box.clientWidth);
  if (Math.abs(to - box.scrollLeft) < 1) return;
  box.scrollLeft = to;
}

function markHostPointer(box) {
  box.dataset.pointer = "";
  document.addEventListener("keydown", restoreHostKeyboardFocus, true);
}

function restoreHostKeyboardFocus(event) {
  if (event.key === "Escape") return;
  document.removeEventListener("keydown", restoreHostKeyboardFocus, true);
  for (const box of document.querySelectorAll(".list-hosts[data-pointer]")) delete box.dataset.pointer;
}

function chooseHost(id, swiping = false) {
  const views = listViews();
  if (!views.includes(id) || id === listHost) return false;
  const from = views.indexOf(listHost);
  const rail = $("list-hosts");
  const previous = rail?.querySelector(`.host-segment[data-host="${listHost}"]`);
  if (!swiping) stopListMotion($("conv-list"));
  setListHost(id);
  renderList(views.indexOf(id) > from ? 1 : -1, swiping);
  glideSelection(previous, rail?.querySelector(".host-segment:has(input:checked)"));
  return true;
}

function previewList(step) {
  const views = listViews();
  const host = views[views.indexOf(listHost) + step];
  if (!host) return null;
  const link = cur();
  const peer = el("ul", { class: "list list-peer" });
  if (host === "active") uiPaintList(peer, link, cachedActive(link), undefined, true);
  else paintList(peer, link, cachedList(link, host), undefined, host);
  return peer;
}

// shiftList moves the list one host tab. A swipe to the left asks for the
// next tab (1), a swipe to the right for the previous (-1). The first and
// the last tab stay where they are.
function shiftList(step, swiping) {
  if (route().name !== "list") return false;
  const views = listViews();
  const id = views[views.indexOf(listHost) + step];
  if (!id || !chooseHost(id, swiping)) return false;
  const box = $("list-hosts");
  if (box?.contains(document.activeElement)) {
    markHostPointer(box);
    box.querySelector("input:checked")?.focus({ preventScroll: true });
  }
  return true;
}

// popLevel leaves the conversation on show for the one above it. A side
// chat or a subagent returns to its parent; any other conversation returns
// to the list.
function popLevel() {
  const page = document.getElementById("view");
  if (!page || page.dataset.page !== "conversation") return false;
  const href = page.querySelector("a.kin-main")?.getAttribute("href") || "";
  if (href.startsWith("#/") && href !== "#/") return nav.go(href, "go");
  return nav.go("#/", "back");
}

// paintListView builds the list page of the node and host on show into a layer, with the rows the cache has:
// nothing is asked of the node. renderList does it for the view and then reads the list; nav.js does it for
// the layer beneath a page that was reached with no list behind it.
let listRefresh = null; // the refresh of the list that stands: its button's tap, and a pull on the list
function paintListView(into, slide = 0, swiping = false) {
  const link = cur();
  const host = listHost;
  // A list already on this device counts toward the blue number before the
  // network answers, and does not replace a count the node itself gave.
  const cachedHosts = host === "active" ? HOST_IDS : [host];
  for (const id of cachedHosts) {
    const rows = cachedList(link, id);
    if (rows.length) noteHostWork(link, id, rows);
  }
  const kept = slide ? into.querySelector(":scope > .list-head") : null;
  const shell = kept?.querySelector(":scope > .list-hosts-shell");
  const tabs = shell?.querySelector("#list-hosts") || kept?.querySelector("#list-hosts");
  let head;
  if (tabs) {
    head = kept;
    for (const n of [...head.children]) if (n !== shell && n !== tabs && n.tagName !== "H1") n.remove();
    for (const input of tabs.querySelectorAll("input")) input.checked = input.value === host;
    paintHostMarks(link, tabs);
  } else head = el("div", { class: "head list-head" }, el("h1", { class: "visually-hidden" }, "对话"), listHostControl(link));
  const refresh = iconButton(el("button", { class: "btn small refresh-list", type: "button" }), "refresh", "刷新");
  listRefresh = () => busy(refresh, () => loadList(link, host));
  refresh.addEventListener("click", listRefresh);
  const hours = el("button", { id: "recent-window", class: "recent-window", type: "button", disabled: host !== "active", "aria-hidden": host !== "active" ? "true" : null }, `${recentHours()}小时`);
  hours.title = `最近 ${recentHours()} 小时 · 点击切换时间范围`;
  hours.setAttribute("aria-label", hours.title);
  hours.addEventListener("click", () => {
    nextRecentHours();
    renderList();
  });
  head.append(hours, refresh);
  const ul = el("ul", { class: "list", id: "conv-list" });
  if (tabs) {
    for (const n of [...into.children]) if (n !== head && n.id !== "notices") n.remove();
    into.append(ul);
  } else into.replaceChildren(head, ul);
  paintNoticeGroup(ul);
  if (host === "active") uiPaintList(ul, link, cachedActive(link), undefined, true);
  else paintList(ul, link, cachedList(link, host), undefined, host);
  const box = head.querySelector("#list-hosts");
  syncHostSelection(box, !!tabs);
  if (tabs && !swiping && !motionReduced()) {
    ul.dataset.direction = slide > 0 ? "forward" : "back";
    motionOnce(ul, "motion-list-switch");
  }
  return ul;
}

async function renderList(slide = 0, swiping = false) {
  const link = cur();
  const host = listHost;
  const v = nav.listView() || view();
  const ul = paintListView(v, slide && v.dataset.page === "list" ? slide : 0, swiping);
  if (ul.querySelector("a.conv")) metrics.mark("shown");
  await loadList(link, host).catch((e) => listFailed(ul, host, e));
}

// listAgain reads the list that stands again in place: its rows stay where they are. After a reconnect, and
// when the page comes back to the list it kept beneath another page.
function listAgain(link) {
  const ul = $("conv-list");
  // Opening a thread on a different host changes both the rows and the selected segment.
  if (!ul || $("list-hosts")?.querySelector("input:checked")?.value !== listHost) {
    renderList();
    return;
  }
  paintNoticeGroup(ul);
  if (!ul.querySelector("a.conv") && link) {
    const host = listHost;
    if (host === "active") uiPaintList(ul, link, cachedActive(link), undefined, true);
    else paintList(ul, link, cachedList(link, host), undefined, host);
    if (ul.querySelector("a.conv")) metrics.mark("shown");
  }
  loadList(link, listHost).catch((e) => listFailed(ul, listHost, e));
}

// listFailed says why a list could not be had. For Codex and Kiro, a node
// that refuses or cannot serve the host replaces the rows (they may be stale
// by now) with its reason; otherwise the rows stay and only an empty list
// shows the error.
function listFailed(ul, host, e) {
  if (ul !== $("conv-list")) return;
  const show = (text, raw) => {
    const li = el("li", { class: "empty list-error" }, text);
    if (raw) li.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
    ul.replaceChildren(li);
  };
  if (HOST_IDS.includes(host) && host !== "cursor" && ["unauthorized", "unsupported", "unavailable", "bad_request"].includes(e?.code)) {
    const label = hostOf(host).label;
    if (e.code === "unsupported") {
      show(`这台电脑还没打开 ${label}：在电脑上的 tether 里打开它，或者升级 tether，再回来刷新`, "");
      return;
    }
    if (e.code === "unauthorized") {
      show(e.message, "");
      return;
    }
    show(e.code === "unavailable" ? `${label} 现在不可用：${errorText(e)}` : errorText(e), errorRawMuted(e));
    return;
  }
  if (!ul.querySelector("a.conv")) show(errorText(e), errorRawMuted(e));
}

function cachedList(link, host) {
  return link?.node?.id ? store.listOf(localStorage, link.node.id, host) : [];
}

// noteOpened records that the conversation this page is looking at was opened
// as of this list, so finishing while it is open does not put the unread dot back.
function noteOpened(link, host, list) {
  if (!link?.node?.id || !current || current.host !== host || !current.id) return;
  const row = (list || []).find((c) => String(c?.id || "") === String(current.id));
  const at = Number(row?.updated_at) || Number(link.updated.get(convKey(host, current.id))) || Date.now();
  store.markOpened(localStorage, link.node.id, current.id, host, at);
  // the host badge counts tether.ui.seen, the row dot counts the opened record.
  // Opening only wrote seen once, so a turn that finished while this page was
  // open left the badge up and the row unmarked.
  markSeen(host, current.id, at);
}

// convActive is a conversation that is still running or waiting for an answer.
function convActive(c) {
  return c?.asking === true || !!c?.generating || c?.status === "generating";
}

// convRecent is one 最近 keeps: still running or waiting, or touched inside
// the window the owner set (eight hours until they change it).
function convRecent(c, now = Date.now()) {
  if (convActive(c)) return true;
  const at = Number(c?.updated_at) || 0;
  return at > 0 && now - at <= recentHours() * 3600_000;
}

// orderRecent puts workspaces that still have a running conversation first,
// then the others by the newest touch. Inside a workspace, a running
// conversation comes before one that is finished. A workspace with no path
// stays last.
function orderRecent(list) {
  const groups = new Map();
  for (const c of list || []) {
    const path = c?.workspace || "";
    if (!groups.has(path)) groups.set(path, []);
    groups.get(path).push(c);
  }
  const newest = (rows) => rows.reduce((at, c) => Math.max(at, Number(c?.updated_at) || 0), 0);
  const ordered = [...groups.entries()].sort((a, b) => {
    const aEmpty = a[0] ? 0 : 1;
    const bEmpty = b[0] ? 0 : 1;
    if (aEmpty !== bEmpty) return aEmpty - bEmpty;
    const aRun = a[1].some(convActive) ? 1 : 0;
    const bRun = b[1].some(convActive) ? 1 : 0;
    if (aRun !== bRun) return bRun - aRun;
    return newest(b[1]) - newest(a[1]);
  });
  const out = [];
  for (const [, rows] of ordered) {
    rows.sort((a, b) => {
      const aRun = convActive(a) ? 1 : 0;
      const bRun = convActive(b) ? 1 : 0;
      if (aRun !== bRun) return bRun - aRun;
      return (Number(b?.updated_at) || 0) - (Number(a?.updated_at) || 0);
    });
    out.push(...rows);
  }
  return out;
}

function orderSections(sections) {
  return (sections || [])
    .map(section => ({ host: section.host, list: orderRecent(section.list) }))
    .sort((left, right) => HOST_IDS.indexOf(left.host) - HOST_IDS.indexOf(right.host));
}

function recentSections(link, lists) {
  const now = Date.now();
  const sections = [];
  for (const host of HOST_IDS) {
    const source = lists ? (lists[host] || []) : (cachedList(link, host) || []);
    const list = source.filter((c) => convRecent(c, now));
    if (list.length) sections.push({ host, list });
  }
  return orderSections(sections);
}

function cachedActive(link) {
  return recentSections(link);
}

// paintList keeps the node's order (newest first). Cursor's list, as its
// sidebar, puts what still runs or waits first, and its workspace with it.
function paintList(ul, link, list, emptyText, host) {
  const rows = host === "cursor" ? [...(list || [])].sort((a, b) => Number(convActive(b)) - Number(convActive(a))) : list || [];
  uiPaintList(ul, link, [{ host, list: rows }], emptyText, false);
}

// A list request may have left before this conversation's last activity
// event. Keep that event (including null) through this paint and cache write.
function mergeRowActivity(link, host, list, ticket) {
  const state = current;
  if (host !== "cursor" || state?.link !== link || state.host !== host || state.rowActivity?.ticket !== ticket) return;
  const row = list?.find((c) => c?.id === state.id && c.source === "molten");
  if (row && !row.asking && (row.generating || row.status === "generating")) row.activity = state.rowActivity.activity;
}

async function loadList(link, host = listHost) {
  const ticket = ++listTicket;
  const ul = $("conv-list");
  if (!ul || !link || !link.ready) return;
  const receipts = link.pendingReceipts;
  if (host === "active" || host === "codex") link.codexBadgeRequest = null;
  else if (receipts) refreshCodexBadge(link);
  listAskedAt = Date.now();
  if (host === "active") return loadActive(link, ul, ticket, receipts);
  const list = await hostCall(link, host, "list", { limit: 50 });
  if (ticket !== listTicket || link !== cur() || ul !== $("conv-list") || host !== listHost) return;
  mergeRowActivity(link, host, list, ticket);
  for (const c of list || []) link.updated.set(convKey(host, String(c?.id || "")), Number(c?.updated_at) || 0);
  if (link.node.id) store.putList(localStorage, link.node.id, list || [], host);
  if (host === "codex" && link.pendingReceipts === receipts) link.pendingReceipts = null;
  // the list on show is in step with the node as of now, and stays so while this connection lasts (wentAway)
  link.listAt.set(host, Date.now());
  link.listed = host;
  noteOpened(link, host, list || []);
  noteHostWork(link, host, list || []);
  paintList(ul, link, list, "还没有对话", host);
  metrics.mark("shown");
  metrics.mark("list");
  prefetchThreads(link, list || [], host);
}

// loadActive reads every host and keeps conversations touched inside the
// recent window, running ones first. A host that cannot be read is left out;
// the others still show. Nothing is stored under the name "active".
async function loadActive(link, ul, ticket, receipts) {
  const results = await Promise.all(HOST_IDS.map(async (host) => {
    try {
      return { host, list: (await hostCall(link, host, "list", { limit: 50 })) || [] };
    } catch (error) {
      return { host, error };
    }
  }));
  if (ticket !== listTicket || link !== cur() || ul !== $("conv-list") || listHost !== "active") return;
  const sections = [];
  const errors = [];
  for (const r of results) {
    if (r.error) {
      if (["unauthorized", "unsupported"].includes(r.error.code)) noteHostWork(link, r.host, null);
      errors.push(r);
      continue;
    }
    mergeRowActivity(link, r.host, r.list, ticket);
    for (const c of r.list) link.updated.set(convKey(r.host, String(c?.id || "")), Number(c?.updated_at) || 0);
    if (link.node.id) store.putList(localStorage, link.node.id, r.list, r.host);
    if (r.host === "codex" && link.pendingReceipts === receipts) link.pendingReceipts = null;
    link.listAt.set(r.host, Date.now());
    noteOpened(link, r.host, r.list);
    noteHostWork(link, r.host, r.list);
    sections.push({ host: r.host, list: r.list });
  }
  const shown = recentSections(link, Object.fromEntries(sections.map((s) => [s.host, s.list])));
  if (!shown.length && errors.length === HOST_IDS.length) {
    listFailed(ul, errors[0].host, errors[0].error);
    return;
  }
  link.listAt.set("active", Date.now());
  link.listed = "active";
  uiPaintList(ul, link, shown, `最近 ${recentHours()} 小时没有动作`, true);
  metrics.mark("shown");
  metrics.mark("list");
  let left = PREFETCH;
  for (const s of shown) {
    if (left <= 0) break;
    prefetchThreads(link, s.list.slice(0, left), s.host);
    left -= Math.min(left, s.list.length);
  }
}

const PREFETCH = 5; // the newest conversations whose last page is fetched ahead

// prefetchThreads reads the last page of the newest conversations into the
// cache, so that opening one shows it at once; one cached since its last
// update, one being generated (it changes with every event) and one
// already tried at this updated_at in this session are left alone, so a
// read that failed is not retried until the conversation changes, and a
// node that does not let this device read a host's conversations stops that
// host's prefetching for good.
function prefetchThreads(link, list, host) {
  if (!link.node.id || link.noPrefetch.has(host)) return;
  const todo = [];
  for (const c of list) {
    if (todo.length >= PREFETCH) break;
    const id = String(c?.id || "");
    const updated = Number(c?.updated_at) || 0;
    if (!id || c.generating) continue;
    const key = convKey(host, id);
    const cached = store.threadOf(localStorage, link.node.id, id, host);
    if ((cached && cached.updatedAt && cached.updatedAt >= updated) || link.prefetched.get(key) === updated) continue;
    link.prefetched.set(key, updated);
    todo.push({ c, id, updated });
  }
  const fetchOne = ({ c, id, updated }) =>
    hostCall(link, host, "read", { id, limit: 40 })
      .then((page) => {
        if (!link.node.id || (current?.id === id && current?.host === host)) return; // the open one keeps its own page
        const now = store.threadOf(localStorage, link.node.id, id, host);
        if (now && now.updatedAt >= updated) return; // a newer page was cached meanwhile
        store.putThread(localStorage, link.node.id, id, { title: String(c.title || ""), bubbles: page.bubbles || [], lastRow: page.next_after_rowid || 0, nextBefore: page.next_before_rowid || 0, updatedAt: updated, syncedAt: Date.now(), receipts: now?.receipts }, host);
      })
      .catch((e) => {
        if (e.code === "unauthorized" || e.code === "unsupported") link.noPrefetch.add(host);
      });
  // The first read goes alone: a device that may not read is refused once, not
  // five times (a node closes a session at its third refusal), and the others
  // then do not go out.
  const [first, ...rest] = todo;
  if (first) fetchOne(first).finally(() => (link.noPrefetch.has(host) ? undefined : rest.forEach(fetchOne)));
}

async function refreshCodexBadge(link) {
  const receipts = link.pendingReceipts;
  if (!receipts || link.codexBadgeRequest?.receipts === receipts || !link.ready || !cachedList(link, "codex").length) return;
  const request = { receipts };
  link.codexBadgeRequest = request;
  try {
    const rows = await hostCall(link, "codex", "list", { limit: 50 });
    if (link.codexBadgeRequest !== request || link.pendingReceipts !== receipts || link !== cur() || !link.ready || !Array.isArray(rows)) return;
    store.putList(localStorage, link.node.id, rows, "codex");
    link.pendingReceipts = null;
    noteHostWork(link, "codex", rows);
  } catch (error) {
    if (link.codexBadgeRequest !== request || link !== cur()) return;
    if (["unauthorized", "unsupported"].includes(error?.code)) noteHostWork(link, "codex", null);
    else console.warn("[codex] badge refresh failed", error?.code || "unavailable");
  } finally {
    if (link.codexBadgeRequest === request) link.codexBadgeRequest = null;
  }
}

function scheduleListRefresh() {
  clearTimeout(listTimer);
  listTimer = setTimeout(() => {
    if (route().name === "list" || nav.listView()) loadList(cur(), listHost).catch(() => {});
  }, 600);
}

// --- the model of a send -----------------------------------------------------
// A send may name a model (Codex's a reasoning effort too), and so may
// Cursor's 继续 and a new conversation; the host goes on with it for the turns
// after (hosts.js pick). The list is read only when the choice is opened
// (Cursor brings the conversation to the front on the computer to read it)
// and is kept a few minutes per conversation. A list that cannot be read
// leaves the send as it is; one the node refuses (not granted, or too old to
// know it) takes the choice away on this connection.

const MODELS_FOR = 5 * 60 * 1000;
const EFFORT_TEXT = { none: "关", minimal: "最低", low: "低", medium: "中", high: "高", xhigh: "极高", off: "关", max: "最大", ultra: "超高" };
const effortText = (e) => EFFORT_TEXT[e] || e;

// modelList is a host's answer as the choice offers it: the models (with why
// one cannot be chosen from here, and Codex's efforts; one Codex hides from
// its own picker is left out unless it is the one in use), the one in use,
// and whether Cursor runs several at once (then none is chosen from here).
function modelList(h, r) {
  const text = (v) => (typeof v === "string" ? v : "");
  const c = r?.current;
  const using = text(c?.model_id) || (c?.auto ? "default" : "");
  // Molten's catalog already has its own Auto (auto-smart). A second Auto
  // with id "default" would be a model the daemon does not offer.
  const molten = r?.source === "molten";
  const models = h.models && !molten ? [{ id: "default", label: "Auto", why: "", efforts: [], defaultEffort: "", fast: false, defaultFast: false }] : [];
  for (const m of Array.isArray(r?.models) ? r.models : []) {
    const id = text(m?.id);
    if (!id || models.some((x) => x.id === id) || (m.hidden === true && id !== using)) continue;
    const why = m.max_only ? "仅 Max 可用，请在电脑上选" : m.needs_confirmation ? "要在电脑上确认，请在电脑上选" : "";
    const efforts = (Array.isArray(m.efforts) ? m.efforts : []).filter((e) => typeof e === "string" && e);
    models.push({ id, label: text(m.display) || id, why, efforts, defaultEffort: text(m.default_effort), effortParam: text(m.effort_param), fast: m.fast === true, defaultFast: m.default_fast === true, maxOnly: m.max_only === true, needsConfirmation: m.needs_confirmation === true, hidden: m.hidden === true });
  }
  if (h.id === "codex" || h.id === "claude") {
    const labels = new Set(), duplicates = new Set();
    for (const m of models) {
      if (labels.has(m.label)) duplicates.add(m.label);
      labels.add(m.label);
    }
    for (const m of models) if (duplicates.has(m.label)) m.label = m.id;
  }
  const current = using ? { id: using, label: models.find((m) => m.id === using)?.label || text(c.display) || using, effort: text(c.effort), fast: typeof c.fast === "boolean" ? c.fast : null } : null;
  return { models, current, multi: !!r?.multi_model };
}

// readModels answers the model list of a conversation (id "" for a new one):
// the one read in the last few minutes, else the host's.
async function readModels(link, host, id, background = false) {
  const key = convKey(host, id);
  const kept = link.models.get(key);
  if (kept && Date.now() - kept.at < MODELS_FOR) return kept.list;
  // Opening the picker while its chip is loading shares the same request.
  link.modelReads ||= new Map();
  const h = hostOf(host);
  const front = background && h.pick.foregroundOnly;
  // A Molten conversation is named once its read said so. Naming it does not
  // focus a Glass window: the node answers Molten before it touches a window.
  const moltenNamed = !!(id && link.moltenConvs?.has(id));
  const omitId = front && !moltenNamed;
  const requestKey = key + (omitId ? ":front" : "");
  if (link.modelReads.has(requestKey)) return link.modelReads.get(requestKey);
  const reading = callGuarded(link, h.pick.list, id && !omitId ? { id } : {}, state.device.id).then((answer) => {
    // A background read of a Glass conversation omits the id, so the desktop
    // window is not focused. Molten answers an unnamed read with conversation
    // "" and source molten; that catalog still belongs to the open conversation.
    const moltenCatalog = answer?.source === "molten" && answer?.conversation === "";
    if (front && answer?.conversation !== id && !moltenCatalog) return null;
    const list = modelList(h, answer);
    // An unnamed Molten read with no current model is not this conversation's.
    // The named read that follows fills the chip; caching the empty one would keep it.
    if (omitId && moltenCatalog && !list.current) return list;
    link.models.set(key, { at: Date.now(), list });
    return list;
  }).finally(() => link.modelReads.delete(requestKey));
  link.modelReads.set(requestKey, reading);
  return reading;
}

// modelName is a model as a conversation's list named it.
function modelName(link, host, id, model) {
  const list = link.models.get(convKey(host, id))?.list;
  return list?.models.find((m) => m.id === model)?.label || (list?.current?.id === model ? list.current.label : "") || (model === "default" ? "Auto" : model);
}

// listboxKeys moves the focus through a listbox of buttons with the arrow
// keys, Home and End.
function listboxKeys(box) {
  box.addEventListener("keydown", (event) => {
    const options = [...box.querySelectorAll("button:not(:disabled)")];
    const index = options.indexOf(document.activeElement);
    let next;
    if (event.key === "ArrowDown") next = (index + 1) % options.length;
    else if (event.key === "ArrowUp") next = (index - 1 + options.length) % options.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = options.length - 1;
    else return;
    event.preventDefault();
    options.forEach((option, i) => { option.tabIndex = i === next ? 0 : -1; });
    options[next]?.focus({ preventScroll: true });
    options[next]?.scrollIntoView({ block: "nearest", behavior: "instant" });
  });
}

// modelChoice is the model choice of a composer (id: its conversation, "" for
// a new one), or null where the host has none: a chip that opens the list,
// and what the next send names (choice, as args; nothing chosen is the model
// already in use, or the host's default for a new conversation, and names
// nothing). sent() clears the choice once a send took it, and answers what to
// add to the toast.
function modelChoice(link, host, id, chipId) {
  const h = hostOf(host);
  const pick = h.pick;
  if (!pick || (!id && !pick.fresh)) return null;
  const fresh = !id;
  const key = convKey(host, id);
  let model = "", effort = "", fast = null;
  // epoch moves whenever the local choice moves, so a send that lands does
  // not clear a choice made while it was in flight.
  let epoch = 0;
  const chipText = el("span", { class: "model-chip-text" });
  const chip = el("button", { class: "btn small model-chip", type: "button", id: chipId, "aria-haspopup": "dialog", "aria-expanded": "false" }, chipText);
  chip.hidden = ["unauthorized", "unsupported"].some((code) => link.denied.has(`${code}:${pick.list}`));
  // the model in use, where one is: a list read for a new conversation names the one of the window in front
  const inUse = (list) => (fresh ? null : list?.current || null);
  const known = () => {
    const kept = link.models.get(key);
    return kept && Date.now() - kept.at < MODELS_FOR ? kept.list : null;
  };
  const words = (m, e) => {
    const name = m ? modelName(link, host, id, m) : "";
    return name && e ? `${name} · ${effortText(e)}` : name || (e ? `力度 ${effortText(e)}` : "");
  };
  const fastWord = () => (fast === true ? "更快" : fast === false ? "不加速" : "");
  const paint = () => {
    const using = inUse(known());
    const chosen = !!(model || effort || fast !== null);
    const shownModel = chosen ? (model || (fast !== null ? using?.id || "" : "")) : using?.id;
    const shownEffort = chosen ? effort : using?.effort;
    const shownFast = fast !== null ? fast : (!chosen && typeof using?.fast === "boolean" ? using.fast : null);
    const fastFace = shownFast === true ? "更快" : shownFast === false ? "不加速" : "";
    // replaceChildren turns a null into the text "null": only the parts there are.
    // A conversation whose host named no model says 默认, same as a new one's default.
    chipText.replaceChildren(...[el("span", { class: "model-chip-name" }, shownModel ? words(shownModel, "") : shownEffort ? "力度" : (fast !== null ? fastWord() : fastFace) || (fresh ? "默认模型" : "默认")),
      shownEffort ? el("span", { class: "model-chip-effort" }, `${shownModel ? " · " : " "}${effortText(shownEffort)}`) : null,
      shownFast !== null && (shownModel || shownEffort) ? el("span", { class: "model-chip-fast" }, ` · ${fastFace}`) : null].filter(Boolean));
    chip.dataset.chosen = String(chosen);
    const face = chipText.textContent;
    // with nothing chosen and nothing read, the chip's face is a placeholder, not a model in use
    const named = !!(shownModel || shownEffort || shownFast !== null);
    const label = `${fresh ? "新对话的模型" : "本轮模型"}：${chosen ? face : fresh ? "默认模型" : named ? `当前 ${face}` : "默认"}`;
    chip.setAttribute("aria-label", label);
    chip.title = label;
  };
  paint();

  chip.addEventListener("click", () => {
    if (document.querySelector("dialog[open]")) return;
    const close = iconButton(el("button", { class: "btn small", type: "button" }), "close", "关闭模型选择");
    const status = el("p", { class: "hint model-load-state", role: "status" }, "正在读取模型…");
    const models = el("div", { class: "model-choices", role: "listbox", "aria-label": "模型" });
    // the level's name is on the stop it picks; the head only adds whether it is the default or the one in use
    const readout = pick.effort ? el("span", { class: "effort-readout", id: "effort-readout" }, "") : null;
    const effortHead = pick.effort ? el("div", { class: "effort-head", hidden: true },
      el("h3", { class: "model-effort-head", id: "model-effort-head" }, "力度"), readout) : null;
    const effortBox = pick.effort ? el("div", { class: "effort-slider", hidden: true },
      el("input", { type: "range", min: "0", max: "0", step: "1", value: "0", "aria-labelledby": "model-effort-head", "aria-valuetext": "" }),
      el("div", { class: "effort-ticks", "aria-hidden": "true" })) : null;
    const fastBtn = pick.effort ? el("button", { type: "button", class: "motion-toggle fast-switch", role: "switch", "aria-checked": "false", "aria-label": "更快" },
      el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" }))) : null;
    const fastRow = fastBtn ? el("div", { class: "fast-row", hidden: true }, el("span", { class: "fast-label" }, "更快"), fastBtn) : null;
    const settings = pick.effort ? el("div", { class: "model-settings", hidden: true }, effortHead, effortBox, fastRow) : null;
    const done = pick.effort ? el("button", { class: "btn primary", type: "button", hidden: true }, "完成") : null;
    const dialog = el("dialog", { id: "model-dialog", class: "local-dialog model-dialog", "aria-labelledby": "model-dialog-title" },
      el("div", { class: "workspace-dialog-head" },
        el("div", {}, el("h2", { id: "model-dialog-title" }, fresh ? "新对话的模型" : "本轮模型")),
        close),
      status, models, settings, done ? el("div", { class: "dialog-actions" }, done) : null);
    let list = null;
    const option = (value, label, note, selected, disabled, onclick) =>
      el("button", { type: "button", class: "model-option", role: "option", "aria-selected": String(selected), tabindex: selected ? 0 : -1, "data-value": value, disabled, onclick },
        el("span", { class: "model-option-copy" },
          el("span", { class: "model-option-name model-option-label", title: label }, label),
          note ? el("span", { class: "model-option-note" }, note) : null),
        el("span", { class: "model-check", "aria-hidden": "true" }));
    // the model the send goes with: the one chosen, else the one in use
    const going = () => list?.models.find((m) => m.id === (model || inUse(list)?.id));
    // Cursor runs several models at once in this conversation: none is chosen from here
    const several = () => !fresh && !!list?.multi;
    const paintOptions = () => {
      const using = inUse(list);
      // An existing conversation has no separate 不变 row: the model in use is
      // the selected row, and choosing it again names nothing on the send.
      const rows = [];
      if (fresh) rows.push(option("", "默认", `用 ${h.label} 默认的模型`, !model, false, () => choose("")));
      for (const m of list?.models || []) {
        const on = model ? model === m.id : m.id === using?.id;
        rows.push(option(m.id, m.label, m.why || "", on, !!m.why || several(), () => choose(m.id)));
      }
      models.replaceChildren(...rows);
      if (!effortBox) return;
      const g = going();
      const offered = g?.efforts || [];
      const range = effortBox.querySelector("input");
      const ticks = effortBox.querySelector(".effort-ticks");
      // The stops are the levels themselves. The thumb sits on the level in
      // use, or the model's default, until the slider is moved. Leaving it
      // there sends no effort.
      const carried = offered.includes(effort) ? effort : "";
      const live = !model && using && g?.id === using.id && offered.includes(using.effort) ? using.effort : "";
      const fallback = offered.includes(g?.defaultEffort) ? g.defaultEffort : (offered[0] || "");
      const picked = carried || live || fallback;
      const at = Math.max(0, offered.indexOf(picked));
      range.max = String(Math.max(0, offered.length - 1));
      range.value = String(offered.length ? at : 0);
      range.dataset.stops = offered.join(",");
      const labelOf = (e) => effortText(e);
      const note = [picked && picked === g?.defaultEffort ? "默认" : "", picked && !model && picked === using?.effort ? "正在用" : ""].filter(Boolean).join("，");
      const shownStop = note ? `${labelOf(picked)}（${note}）` : labelOf(picked);
      readout.textContent = note;
      range.setAttribute("aria-valuetext", shownStop);
      ticks.replaceChildren(...offered.map((e) => el("button", { type: "button", class: e === picked ? "effort-stop is-current" : "effort-stop", "aria-pressed": String(e === picked), onclick: () => chooseEffort(e) }, labelOf(e))));
      const showFast = !!g?.fast;
      const fastOn = fast !== null ? fast : (!model && using && g?.id === using.id && typeof using.fast === "boolean" ? using.fast : !!g?.defaultFast);
      fastRow.hidden = !showFast;
      fastBtn.setAttribute("aria-checked", String(showFast && fastOn));
      effortBox.hidden = effortHead.hidden = offered.length === 0;
      settings.hidden = done.hidden = offered.length === 0 && !showFast;
    };
    const refocus = (box) => box.querySelector('[aria-selected="true"]')?.focus({ preventScroll: true });
    const adjustable = () => {
      const g = going();
      return !!(g && ((g.efforts || []).length || g.fast));
    };
    const choose = (m) => {
      if (dialog.dataset.closing) return;
      epoch++;
      const usingId = fresh ? "" : inUse(list)?.id || "";
      const next = usingId && m === usingId ? "" : m;
      if (next !== model) fast = null;
      model = next;
      if (effort && !(going()?.efforts || []).includes(effort)) effort = "";
      if (fast !== null && !going()?.fast) fast = null;
      paint();
      // A host that can name an effort still has models with none (Cursor's
      // Auto). Choosing one of those, when it also has no Fast switch, is the
      // whole choice, so the dialog closes.
      if (!effortBox || !adjustable()) {
        closeLocalDialog(dialog, "select");
        return;
      }
      paintOptions();
      refocus(models);
    };
    const chooseEffort = (e) => {
      if (dialog.dataset.closing) return;
      epoch++;
      effort = e;
      paint();
      paintOptions();
    };
    listboxKeys(models);
    fastBtn?.addEventListener("click", () => {
      if (dialog.dataset.closing) return;
      epoch++;
      fast = fastBtn.getAttribute("aria-checked") !== "true";
      paint();
      paintOptions();
    });
    effortBox?.querySelector("input")?.addEventListener("input", () => {
      if (dialog.dataset.closing) return;
      const range = effortBox.querySelector("input");
      const stops = (range.dataset.stops || "").split(",").filter((s) => s);
      const raw = stops[Number(range.value)] || "";
      if (raw) chooseEffort(raw);
    });
    close.addEventListener("click", () => closeLocalDialog(dialog, "cancel"));
    done?.addEventListener("click", () => closeLocalDialog(dialog, "select"));
    dialog.addEventListener("cancel", (event) => { event.preventDefault(); closeLocalDialog(dialog, "cancel"); });
    dialog.addEventListener("click", (event) => {
      if (event.target !== dialog) return;
      const rect = dialog.getBoundingClientRect();
      if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) closeLocalDialog(dialog, "cancel");
    });
    const onRoute = () => closeLocalDialog(dialog, "cancel");
    window.addEventListener("hashchange", onRoute);
    dialog.addEventListener("close", () => {
      window.removeEventListener("hashchange", onRoute);
      dialog.remove();
      chip.setAttribute("aria-expanded", "false");
      // Closing hands focus back to the chip. That focus darkens the whole
      // prompt and does not match :focus, so a chip rule cannot exclude it.
      const drop = () => { if (chip.isConnected && document.activeElement === chip) chip.blur(); };
      drop();
      queueMicrotask(drop);
    }, { once: true });
    paintOptions();
    document.body.append(dialog);
    chip.setAttribute("aria-expanded", "true");
    dialog.showModal();
    refocus(models);
    let reading = false;
    const load = () => {
      if (reading || cur() !== link || !dialog.open || dialog.dataset.closing) return;
      status.hidden = false;
      status.classList.remove("form-error");
      if (!link.ready) {
        status.textContent = "正在连接电脑，连上后会自动读取模型";
        return;
      }
      reading = true;
      status.textContent = "正在读取模型…";
      readModels(link, host, id).then((read) => {
        if (!dialog.open || dialog.dataset.closing) return;
        list = read;
        paint();
        status.textContent = several() ? "这个对话同时用几个模型：换模型请在电脑上操作" : list.models.length ? "" : `${h.label} 没有给出可选的模型`;
        status.hidden = !status.textContent;
        paintOptions();
        refocus(models);
      }, (err) => {
        if (!dialog.open || dialog.dataset.closing) return;
        if (err.code === "unauthorized" || err.code === "unsupported") {
          chip.hidden = true;
          closeLocalDialog(dialog, "cancel");
          toast(err.code === "unsupported" && host === "cursor" ? "电脑上的 tether 或 Cursor 补丁太旧，选不了模型：升级 tether、在「设置」页重新打补丁后再试；不选模型照样能发" : err.message, "error");
          return;
        }
        if (link.ready) {
          status.replaceChildren(document.createTextNode(`读不到模型列表：${errorText(err)}；不选模型照样能发`));
          const raw = errorRawMuted(err);
          if (raw) status.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
        } else status.textContent = "连接断了，连上后会自动读取模型";
        status.classList.toggle("form-error", link.ready);
      }).finally(() => { reading = false; });
    };
    dialog.addEventListener("tether-ready", load);
    load();
  });

  return {
    chip,
    async refresh() {
      if (!link.ready || !chip.isConnected || cur() !== link) return;
      chip.hidden = ["unauthorized", "unsupported"].some((code) => link.denied.has(`${code}:${pick.list}`));
      if (chip.hidden) return;
      if (fresh) { paint(); return; }
      try {
        await readModels(link, host, id, true);
        if (chip.isConnected && cur() === link) paint();
      } catch (err) {
        if (err.code === "unauthorized" || err.code === "unsupported") {
          chip.hidden = true;
          if (chip.isConnected && !document.getElementById("model-dialog")) toast(err.message, "error");
        }
        // The picker reports other failures when opened; reading its label never blocks a send.
      }
    },
    choice: () => {
      const named = model || ((effort || fast !== null) && pick.effortWithModel ? inUse(known())?.id || "" : "");
      return { ...(named ? { model: named } : {}), ...(effort ? { effort } : {}), ...(fast !== null ? { fast } : {}) };
    },
    snapshot: () => ({ model, effort, fast }),
    restore(saved) {
      epoch++;
      model = saved?.model || "";
      effort = saved?.effort || "";
      fast = saved?.fast === true || saved?.fast === false ? saved.fast : null;
      paint();
    },
    apply(c) {
      epoch++;
      model = c?.model || "";
      effort = c?.effort || "";
      fast = c && (c.fast === true || c.fast === false) ? c.fast : null;
      paint();
    },
    sent(queued, named) {
      const at = epoch;
      // named is the choice that send actually carried. A later pick must
      // not be taken as this send's, and must not be cleared by it.
      const used = named && typeof named === "object" ? named : { ...(model ? { model } : {}), ...(effort ? { effort } : {}), ...(fast !== null ? { fast } : {}) };
      const sm = used.model || "";
      const se = used.effort || "";
      const sf = Object.prototype.hasOwnProperty.call(used, "fast") ? used.fast : null;
      if (!sm && !se && sf === null) return "";
      const said = [words(sm || (sf !== null ? inUse(known())?.id || "" : ""), se), sf === true ? "更快" : sf === false ? "不加速" : ""].filter(Boolean).join(" · ");
      const kept = link.models.get(key);
      if (at !== epoch) return queued ? ` · 轮到它时改用 ${said}，之后沿用` : ` · 本轮起改用 ${said}，之后沿用`;
      if (kept) {
        const was = kept.list.current;
        // a queued message names its model when it goes: until then what is in use is not known
        kept.list.current = queued ? null : {
          id: sm || was?.id || "",
          label: sm ? modelName(link, host, id, sm) : was?.label || "",
          effort: se || (sm ? "" : was?.effort || ""),
          fast: sf !== null ? sf : (was?.fast ?? null),
        };
        if (kept.list.current && !kept.list.current.id) kept.list.current = null;
      }
      if (model === sm) model = "";
      if (effort === se) effort = "";
      if (sf !== null && fast === sf) fast = null;
      paint();
      return queued ? ` · 轮到它时改用 ${said}，之后沿用` : ` · 本轮起改用 ${said}，之后沿用`;
    },
    reset() {
      epoch++;
      model = effort = "";
      fast = null;
      paint();
    },
  };
}

// fitChipLine gives the model chip, and a shortcode's token beside it, a line
// of their own over the composer's buttons (data-chip-line) when the row
// would show no more of the model's name than its first letters. It goes by
// the controls' own widths, which are the same on one line or two.
function fitChipLine(composer) {
  const row = composer.querySelector(":scope > .row");
  if (!row || composer.classList.contains("lean") || typeof ResizeObserver !== "function") return;
  // before the next paint, so that a control never shows, nor takes a tap, in the place it is about to leave
  const check = () => {
    const name = row.querySelector(":scope > .model-chip:not([hidden]) .model-chip-name");
    if (!name || !row.clientWidth) {
      composer.removeAttribute("data-chip-line");
      return;
    }
    const full = name.scrollWidth;
    let need = full - name.clientWidth;
    const controls = [...row.children].filter((e) => !e.hidden);
    for (const e of controls) need += e.getBoundingClientRect().width;
    // Account for the gaps between controls even when the chip is on its own line.
    need += (controls.length - 1) * (parseFloat(getComputedStyle(row).columnGap) || 0);
    composer.toggleAttribute("data-chip-line", need - row.clientWidth > Math.max(0, full - 56));
  };
  new ResizeObserver(check).observe(row);
  new MutationObserver(check).observe(row, { subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ["hidden"] });
}

// bindShortcode watches one field. A leading shortcode the catalog can
// match is shown on the chip and marked, with a control that sends this
// message as typed. take() is the text to send: the code is gone when it
// applies. clear() drops that preview without putting the previous choice
// back, which a send that landed does once the picker has recorded it.
function bindShortcode(field, picker, link, host, id) {
  if (!picker || !field) return null;
  const mark = el("span", { class: "shortcode-mark", hidden: true });
  const code = el("span", { class: "shortcode-code" });
  const undo = iconButton(el("button", { class: "btn small shortcode-undo", type: "button" }), "close", "撤销短码");
  mark.append(code, undo);
  let base = null;
  let undone = null;
  const catalog = () => link?.models.get(convKey(host, id))?.list?.models || [];
  const matched = () => {
    if (undone !== null && undone === field.value) return null;
    const r = resolve(field.value, catalog());
    return r.applies ? r : null;
  };
  const paint = () => {
    if (!field.isConnected) return;
    const r = matched();
    if (!r) {
      if (base) { picker.restore(base); base = null; }
      code.textContent = "";
      mark.hidden = true;
      return;
    }
    if (!base) base = picker.snapshot();
    picker.apply(shortChoice(r));
    const parsed = parseShortcode(field.value);
    code.textContent = parsed.ok ? parsed.token : "";
    undo.setAttribute("aria-label", parsed.ok ? `撤销短码 ${parsed.token}，照原文发送` : "撤销短码");
    mark.hidden = false;
  };
  undo.addEventListener("click", () => {
    undone = field.value;
    paint();
    field.focus();
  });
  void familiesReady.then(() => { if (field.isConnected) paint(); });
  return {
    mark,
    note() {
      if (undone !== null && undone !== field.value) undone = null;
      paint();
    },
    paint,
    take() {
      const r = matched();
      if (!r) return field.value;
      // The send carries the same choice the preview shows, even when the
      // field was filled without an input event.
      if (!base) base = picker.snapshot();
      picker.apply(shortChoice(r));
      return r.text;
    },
    hide() { mark.hidden = true; },
    clear() {
      base = null;
      undone = null;
      code.textContent = "";
      mark.hidden = true;
    },
  };
}

// modelRefused is what to say when a host refused the model a send named,
// or "" when the failure is not about it. Nothing was sent then: a model the
// host does not know or will not take from here is refused before anything
// is typed, Codex and Kiro set the model in their window first, and a Kiro
// that offers no choice says so (as unsupported, which hosts.js words as the
// action missing: its own words are in detail). Cursor's sends always exist:
// one of them unsupported is a patch too old to pick a model.
function modelRefused(err, choice, host) {
  const raw = nodeRaw(err);
  const low = raw.toLowerCase();
  const named = !!(choice.model || choice.effort || typeof choice.fast === "boolean");
  if (err.code === "unsupported") {
    if (host === "cursor") return "电脑上的 Cursor 补丁太旧，选不了模型，没有发出去：在「设置」页重新打补丁后再试，或改回当前模型再发";
    const bits = `${err.detail || ""} ${raw}`.toLowerCase();
    return /\bmodel\b/.test(bits) ? `这台电脑上的 ${hostOf(host).label} 选不了模型，没有发出去：改回当前模型再发` : "";
  }
  const refusedUnknown = /refused:\s*unknown model/.test(low);
  const modelish =
    refusedUnknown ||
    err.code === "bad_request" ||
    (err.code === "unavailable" && (/\b(model|effort|fast)\b|max-only|needs confirmation/.test(low)));
  if (!named && !refusedUnknown) return "";
  if (!modelish) return "";
  const said = raw || err.message || "";
  if (!said) return "选的模型没被接受，没有发出去：换一个，或不选模型再试";
  return `选的模型没被接受，没有发出去（${said}）：换一个，或不选模型再试`;
}

// pictureRefused is what to say when a send's pictures were not taken, or ""
// when the failure is not about them. Nothing was sent then; the pictures
// stay in the strip.
function pictureRefused(err, attached, host) {
  if (!attached.length) return "";
  const said = `${err.detail || ""} ${err.message || ""}`;
  if (err.code === "unsupported" && /picture/i.test(said)) return `电脑上的 ${hostOf(host).label} 现在收不了图片，没有发出去：去掉图片再发`;
  if (err.code === "bad_request" && /attach|picture/i.test(said)) return `图片没被接受，没有发出去（${err.detail || err.message}）：去掉它重新选再发`;
  return "";
}

// --- one conversation ------------------------------------------------------

// hostFailure is what to tell about an action a host did not take. hosts.js
// has already said what to do about a refusal; a node older than the queue
// of Codex, Kiro and DSH answers a send mid-turn "unavailable", and the
// message stays in the box.
function hostFailure(host, err) {
  const label = hostOf(host).label;
  if (err.code === "unauthorized" || err.code === "unsupported") {
    if (/[\u4e00-\u9fff]/.test(err.message || "")) return err.message;
    return errorText(err);
  }
  if (err.code === "unavailable") {
    const raw = err.message || "";
    if (host === "codex") {
      const reason = nodeRaw(err);
      if (/desktop owns this conversation/i.test(reason)) return "桌面端正在使用这个对话，请在电脑上继续，或先关闭该对话";
      if (/may have gone out/i.test(reason)) return "Codex 没有确认发送结果，请先检查对话，避免重复发送";
      if (/could not resume this conversation/i.test(reason)) return "Codex 未能恢复原对话，请检查电脑上的工作区是否仍可用";
    }
    if (/waits on an approval|waiting on a question/i.test(raw)) return `${label} 在等审批或提问：先回答它，再发消息`;
    if (/still (working|running|being delivered)/i.test(raw)) return `${label} 正在生成，稍后再发`;
    if (/has not settled/i.test(raw)) return `${label} 上一句还没发完，稍后再发`;
    if (/no \w+ window/i.test(raw)) return `${label} 里没有打开这个项目的窗口：在电脑上打开这个项目再发`;
    if (/antigravity is not running/i.test(raw)) return "Antigravity 没开，发不了；在电脑上打开它再试";
    if (/tether's dsh bridge is out of date/i.test(raw)) return "tether 的 DSH 插件是旧版，重启 DSH 后生效";
    if (/tether's dsh bridge is not installed/i.test(raw)) return "tether 的 DSH 插件没装";
    if (/\bdsh is not running\b/i.test(raw)) return "电脑上的 DSH 没开";
    return `${label} 现在发不了：${errorText(err)}`;
  }
  return errorText(err);
}

// hostError is hostFailure as an error busy() can toast, with the node's own
// words on a muted line when the page has no sentence for them.
function hostError(host, err) {
  const wrapped = new Error(hostFailure(host, err));
  const hint = errorRawMuted(err);
  if (hint) wrapped.hint = hint;
  return wrapped;
}

// openAgentCite opens an agent a message cites. One that is a conversation
// on this computer (the node says conversation: true) opens as its
// conversation page, under the link's words until the read names it;
// any other opens as the card of its text.
async function openAgentCite(btn) {
  if (document.querySelector("dialog[open]") || btn.getAttribute("aria-busy") === "true") return;
  const id = btn.dataset.agent;
  const words = btn.textContent.trim();
  const link = current?.link || cur();
  if (!link) {
    citeCard(words, null);
    return;
  }
  let read;
  btn.setAttribute("aria-busy", "true");
  try {
    read = { prev: await callGuarded(link, "conversation.read", { transcript: id }, state.device && state.device.id, { manual: true }) };
  } catch (e) {
    read = { err: e };
  } finally {
    btn.removeAttribute("aria-busy");
  }
  if (!btn.isConnected) return; // the reader left the page meanwhile
  if (read.prev && read.prev.conversation === true) {
    const key = convKey("cursor", id);
    if (words && blankTitle(link.titles.get(key))) link.titles.set(key, words);
    nav.go(convHash("cursor", id));
    return;
  }
  citeCard(words, read);
}

// citeCard is the card of a cited agent's text: what the read found (read
// is {prev} or {err}), or that the page is not connected (read null).
function citeCard(words, read) {
  if (document.querySelector("dialog[open]")) return;
  const title = words || "这段记录";
  const body = el("div", { class: "cite-body" });
  const close = el("button", { class: "btn", type: "button" }, "关闭");
  const dialog = el("dialog", { class: "local-dialog agent-cite-dialog", "aria-labelledby": "cite-title" },
    el("h2", { id: "cite-title" }, title), body, el("div", { class: "dialog-actions" }, close));
  close.addEventListener("click", () => closeLocalDialog(dialog, "cancel"));
  dialog.addEventListener("cancel", (e) => { e.preventDefault(); closeLocalDialog(dialog, "cancel"); });
  dialog.addEventListener("close", () => dialog.remove());
  document.body.append(dialog);
  dialog.showModal();
  if (!read) { body.append(el("p", { class: "hint" }, "还没连上，连上后再看。")); return; }
  try {
    if (read.err) throw read.err;
    const prev = read.prev;
    const lines = Array.isArray(prev && prev.lines) ? prev.lines : [];
    const str = (v) => (typeof v === "string" ? v : "");
    const shown = lines.filter((line) => line && (line.role === "user" || line.role === "assistant") && (str(line.text) || (line.role === "user" && (str(line.context) || Array.isArray(line.answers)))));
    if (!prev || !prev.found || shown.length === 0) {
      body.append(el("p", { class: "hint" }, prev && prev.found ? "这段记录没有可显示的文字。" : "这段记录不在这台电脑上。"));
      return;
    }
    // drawn as the thread draws messages: the request in its bubble (context folded under it), replies as markdown
    const thread = el("div", { class: "thread cite-thread" });
    shown.forEach((line, i) => {
      const node = bubbleNode({ role: line.role, text: str(line.text), context: line.role === "user" ? str(line.context) : "", answers: line.role === "user" ? line.answers : undefined }, "cursor");
      if (node) thread.append(node);
      // the first request, then the latest stretch: what lies between was left out
      if (i === 0 && prev.gap && shown.length > 1) thread.append(el("p", { class: "cite-gap" }, "中间省略"));
    });
    body.append(thread);
  } catch (e) {
    const old = e && (e.code === "bad_request" || e.code === "unsupported");
    const line = el("p", { class: "hint" }, old ? "这台电脑上的 tether 还读不了这种链接：先升级电脑上的 tether，再回到本页点一次。" : errorText(e) || "读不到这段记录。");
    if (!old) {
      const raw = errorRawMuted(e);
      if (raw) line.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
    }
    body.replaceChildren(line);
  }
}

async function renderConversation(host, id) {
  const link = cur();
  const h = hostOf(host);
  const key = convKey(host, id);
  const listed = cachedList(link, host);
  const opened = listed.find((c) => String(c?.id || "") === String(id));
  markSeen(host, id, Number(opened?.updated_at) || Date.now());
  if (link.node.id) store.markOpened(localStorage, link.node.id, id, host, Number(opened?.updated_at) || Date.now());
  if (listed.length) noteHostWork(link, host, listed);
  if (listHost !== "active" && listHost !== host) setListHost(host);
  const thread = el("div", { class: "thread", id: "thread", "data-host": host });
  // a tool row opens to the whole of what it worked on, in the thread and in the steps of the turn under way
  const rowTaps = (box) => {
    box.addEventListener("click", (e) => {
      const copy = e.target instanceof Element ? e.target.closest("button.copy-turn") : null;
      if (copy) { copyTurn(copy); return; }
      const cite = e.target instanceof Element ? e.target.closest("button.agent-cite") : null;
      if (cite) { openAgentCite(cite); return; }
      const row = e.target instanceof Element ? e.target.closest(".bubble.tool") : null;
      if (row && !window.getSelection()?.toString()) toggleRow(row); // a selection being made is not a tap
    });
    box.addEventListener("keydown", (e) => {
      if ((e.key === "Enter" || e.key === " ") && e.target instanceof Element && e.target.matches(".bubble.tool")) {
        e.preventDefault();
        toggleRow(e.target);
      }
    });
  };
  rowTaps(thread);
  if ((host === "cursor" || host === "codex") && link && !link.guest) {
    watchImages(thread, {
      nodeId: link.node.id, host, id, ready: () => link.ready,
      call: (args, manual) => guardedCall(link, "conversation.image", host === "cursor" ? args : { ...args, host }, manual),
      preview: args => guardedCall(link, "conversation.preview", { ...args, host }, true),
    });
  }
  // where older messages start: shown (as a spinner) only while they load, hidden when there are none
  const older = el("div", { class: "older", role: "status", "aria-label": "更早的消息", hidden: true }, workMark());
  const queueBox = el("section", { class: "queue", id: "queue", hidden: true, "aria-label": "发送队列" });
  const text = el("textarea", { id: "msg", rows: "1", placeholder: `发消息给 ${h.label}`, maxlength: 65536 });
  let slot = () => {}; // which of send and stop the composer shows; set once both exist
  // The field grows with what is typed. The stop is the textarea's own max-height (a quarter of the screen);
  // past that the extra lines scroll inside the field.
  const grow = () => {
    text.style.height = "auto";
    const max = parseFloat(getComputedStyle(text).maxHeight);
    const cap = Number.isFinite(max) && max > 0 ? max : Math.round(window.innerHeight / 4);
    text.style.height = Math.min(text.scrollHeight, cap) + "px";
    slot();
  };
  text.addEventListener("input", grow);
  // What is typed and not sent is kept as a draft, per node, host and conversation, until a send takes it:
  // leaving the conversation, a reload or a drop does not cost it (store.js; written a moment after the last key).
  // holdDraft is the line of a send still in flight: the box is cleared at once, and a draft write in that
  // moment must keep the line, not the empty box.
  let holdDraft = null;
  const draftLaterKey = "draft:" + key;
  const saveDraft = () => {
    if (link.node.id) store.putDraft(localStorage, link.node.id, id, holdDraft ?? text.value, host);
  };
  if (link.node.id) text.value = store.draftOf(localStorage, link.node.id, id, host);
  const send = el("button", { class: "btn primary send-button", type: "button" }, "发送");
  iconButton(send, "arrow", "发送");
  const cont = h.cont ? el("button", { class: "btn cont-button", type: "button" }, "让它继续") : null;
  // stop shares send's place: it shows while the agent works and nothing is typed (hosts that can be stopped from here)
  const stop = h.actions.stop ? iconButton(el("button", { class: "btn stop-button", type: "button", id: "stop", hidden: true }), "square", "停止") : null;
  // resume shares it too, as in the Codex app: after a turn that stopped midway, with nothing typed and nothing at work
  const resume = h.actions.resume ? iconButton(el("button", { class: "btn resume-button", type: "button", id: "resume", hidden: true }), "play", "继续") : null;
  // what a screen reader hears when a turn starts; what runs is on the live line at the end of the thread
  const genBar = el("span", { class: "visually-hidden", id: "gen-bar", role: "status", hidden: true }, "生成中");
  const asksBox = h.asks || h.questions ? el("section", { class: "asks", id: "asks", hidden: true, "aria-label": "等你回答" }) : null;
  const moltenBox = host === "cursor" ? el("section", { class: "molten-cards", id: "interactions", hidden: true, "aria-label": "待处理" }) : null;
  // a status line only a screen reader hears: the cards appear in a box that was not shown until now
  const askLive = asksBox ? el("p", { class: "visually-hidden", id: "ask-live", role: "status", "aria-live": "polite" }) : null;
  const picker = modelChoice(link, host, id, "model-chip");
  const short = bindShortcode(text, picker, link, host, id);
  const usage = host === "claude" ? null : usageControl({
    host,
    link,
    call: (action, args, manual) => guardedCall(link, action, args, manual),
    tell: (text, extra) => toast(text, "error", extra),
  });
  const state = { id, host, link, loaded: false, firstRow: 0, lastRow: 0, nextBefore: 0, thread, older, cachedAt: 0, pulling: null, pullAgain: false, pullShift: false, generating: false, readAt: 0, heard: { ts: 0, keys: new Set() }, genBar, asksBox, askLive, moltenBox, asks: new Map(), seq: 0, resyncTimer: 0, paintedSig: null, olderTaken: false, olderStale: false, kinOpen: "", terminals: [], termTick: 0, echoes: [], askDrafts: [], source: "", runningTurn: "", interactions: [], followupsLocked: false };
  // what the cache keeps of this view (keepThread): the bubbles on show with where older ones start, the queue,
  // and when the thread was last in step with the node; gapAt is when the link last came back under the view
  Object.assign(state, { kept: null, keptBefore: 0, queue: null, syncedAt: 0, gapAt: 0 });
  state.picker = picker;
  const cached = store.threadOf(localStorage, link.node.id, id, host);
  const known = store.listOf(localStorage, link.node.id, host).find((c) => c.id === id);
  const preferThread = cached?.syncedAt && cached.syncedAt >= listTime(link, host);
  // Only the live line can use a list hint before the read. Routing, stop
  // and the history cursors still follow the thread's own source.
  state.activitySource = preferThread ? cached.source || known?.source : known?.source || cached?.source;
  state.tail = liveTail(host, (working) => liveChanged(state, working), () => state.activitySource);
  rowTaps(state.tail.steps);
  current = state;

  if (cached) {
    thread.append(...groupNodes(cached.bubbles, host));
    markTurnEnds(thread);
    if (cached.title) link.titles.set(key, cached.title);
    state.lastRow = cached.lastRow || 0;
    state.nextBefore = cached.nextBefore || 0;
    if (typeof cached.source === "string" && cached.source) state.source = cached.source;
    state.cachedAt = cached.updatedAt || 0;
    state.syncedAt = cached.syncedAt || 0;
    state.paintedSig = threadSignature(cached.bubbles);
    older.hidden = !state.nextBefore;
    if (state.source === "molten") state.askDrafts = keptAsks(cached.bubbles, host);
  }
  // pictures for the message: the button left of the row, the strip over the field (attach.js); only for a host
  // that takes them, and only while the node says it does
  const pics = h.attach
    ? attachments({
        host,
        conversation: id,
        call: (args) => guardedCall(link, ATTACH_ACTION, args, true),
        cap: () => pictureCap(link.cursor),
        confirm: (message) => askConfirm(message, { title: "仍要上传？", accept: "继续上传", tone: "primary" }),
        tell: (said, extra) => toast(said, "error", extra),
        changed: () => slot(),
      })
    : null;
  state.pics = pics;
  state.syncPics = () => {
    if (!pics) return;
    const on = takesPictures(host, link.cursor) && state.source !== "molten"; // Molten turns a picture away
    pics.button.hidden = !on;
    if (!on && pics.count() === 0) pics.strip.hidden = true;
  };
  const quickReplies = el("div", { class: "quick-replies ai", hidden: true, "aria-label": "AI 建议" });
  const mode = h.codexQueue ? codexSendMode(state) : null;
  const composer = el("div", { class: `composer${h.models || cont ? "" : " lean"}` }, el("label", { for: "msg" }, "消息"), pics?.strip, quickReplies, text, el("div", { class: "row" }, pics?.button, picker?.chip, short?.mark, usage?.button, cont, mode, stop, resume, send), pics?.input);
  if (usage) composer.append(usage.pop);
  fitChipLine(composer);
  state.composer = composer;
  // a Cursor subagent that takes no follow-ups has this line in the composer's place (paintFollowups)
  const lockedNote = host === "cursor" ? el("div", { class: "followups-locked", id: "followups-locked", role: "status", hidden: true }) : null;
  state.lockedNote = lockedNote;
  state.quickReplies = quickReplies;
  state.quickReplyHoldUntil = 0;
  state.quickReplyHolding = false;
  state.quickControls = quickControls(state, quickReplies);
  let quickReplyHoldTimer = 0;
  let quickReplyPress = null;
  const releaseQuickReplyHold = () => {
    quickReplyPress?.abort();
    quickReplyPress = null;
    state.quickReplyHolding = false;
    state.quickReplyHoldUntil = Date.now() + 800;
    clearTimeout(quickReplyHoldTimer);
    quickReplyHoldTimer = setTimeout(() => {
      state.quickReplyHoldUntil = 0;
      if (current === state) syncQuickReplies(state);
    }, 800);
  };
  // A mouse let go outside the row still ends the hold, so the release is
  // heard on the document.
  quickReplies.addEventListener("pointerdown", (event) => {
    if (event.target.closest(".quick-header")) return;
    state.quickReplyHolding = true;
    quickReplyPress?.abort();
    quickReplyPress = new AbortController();
    for (const ev of ["pointerup", "pointercancel"]) document.addEventListener(ev, releaseQuickReplyHold, { capture: true, signal: quickReplyPress.signal });
  });
  state.text = text;
  text.addEventListener("input", () => {
    composer.querySelector(".live-send-fallback:not([data-previous])")?.remove();
    holdDraft = null;
    short?.note();
    syncQuickReplies(state);
    conn.later(draftLaterKey, 400, saveDraft);
  });
  // as in Cursor: while the agent works and the box is empty the send button is stop; with text in the box it is send
  slot = () => {
    const empty = !text.value.trim() && !(pics && pics.count());
    composer.toggleAttribute("data-empty", empty);
    // Cursor's stop is the molten interrupt: only while this read is molten,
    // a turn is still running, and the node's molten control plane is on.
    // The other hosts stop whenever the turn is working and the box is empty.
    const moltenStop = state.host === "cursor" && state.source === "molten" && !!state.runningTurn && state.link?.cursor?.molten?.control === true;
    const activeStop = state.host === "claude" ? !!state.runningTurn && state.generating : state.tail.working || state.generating;
    const stopNow = !!stop && empty && (state.host === "cursor" ? moltenStop : activeStop);
    if (stop) stop.hidden = !stopNow;
    const resumeNow = !!resume && empty && !stopNow && !state.missing && state.resumable === true && !state.tail.working && !state.generating;
    if (resume) resume.hidden = !resumeNow;
    send.hidden = stopNow || resumeNow;
    // a send waits until every picture is on the node
    if (state.missing) {
      send.disabled = true;
      if (cont) cont.disabled = true;
    }
    const waiting = !!pics && (pics.uploading() || pics.failed());
    send.toggleAttribute("data-uploading", waiting);
    if (waiting) send.setAttribute("aria-disabled", "true");
    else send.removeAttribute("aria-disabled");
  };
  state.slot = slot;
  state.syncPics();
  slot();
  syncQuickReplies(state);
  // the list this page came from knows the conversation's project and whether it is mid-turn
  const pendingOpen = pendingNew.get(link)?.get(key);
  pendingNew.get(link)?.delete(key);
  if (pendingOpen?.title && blankTitle(link.titles.get(key))) link.titles.set(key, pendingOpen.title);
  const openedWorkspace = known?.workspace || pendingOpen?.workspace || "";
  const back = iconButton(el("a", { class: "btn back", href: "#/" }), "chevron", "返回");
  // the node can stop a turn that waits on an answer, and the agent does not work meanwhile (the composer
  // shows send, not stop): the way out of the whole turn is in the header, while it waits
  const askStop = h.asks && stop ? iconButton(el("button", { class: "btn danger ask-stop", type: "button", hidden: true, onclick: (e) => state.stopTurn(e) }), "stop", "停止这一轮") : null;
  state.askStop = askStop;
  if (host === "codex") {
    const handback = el("button", { type: "button", id: "handback", class: "btn small", hidden: true }, "交还桌面");
    state.showManaged = (turn) => {
      state.managedTurn = typeof turn === "string" ? turn : "";
      handback.hidden = !state.managedTurn || !link.ready || !deviceGrant(h.actions.stop);
    };
    handback.addEventListener("click", async () => {
      const turn = state.managedTurn;
      if (!turn || current !== state || !link.ready) return;
      const ok = await askConfirm("会中断 Codex 当前回复并暂停排队消息。交还后，请在电脑上打开原对话继续。", { title: "交还桌面？", accept: "中断并交还" });
      if (!ok || current !== state || !link.ready || !turn || turn !== state.managedTurn) return;
      busy(handback, async () => {
        try {
          const reply = await hostCall(link, host, "stop", { id, handoff_turn: turn });
          if (current !== state) return;
          if (!reply?.released) throw new Error("未确认交还，请检查对话状态");
          if (state.managedTurn === turn) state.showManaged("");
          toast("已交还，可在 Codex 原对话继续");
        } catch (err) {
          if (nodeRaw(err) === "managed turn changed") toast("这一轮已结束，没有中断新回复");
          else throw err;
        } finally {
          if (current === state) {
            settleOpen(state);
            loadQueue(state);
          }
        }
      });
    });
    state.handback = handback;
  }
  const header = el(
    "div",
    { class: "head conv-head" },
    back,
    el("div", { class: "conv-title" }, el("h1", { title: id }, link.titles.get(key) || pendingOpen?.title || cached?.title || "对话"), el("div", { class: "conv-meta" }, el("p", { class: "conv-sub" }, [baseName(openedWorkspace), h.label].filter(Boolean).join(" · ")), genBar)),
    state.handback, askStop,
    h.share ? shareButton(link, host, id) : null,
  );
  state.header = header;
  // subagents at work, terminals left running and side chats: Cursor's chips right above the composer, and
  // over them the list of the chip picked (in the queue's place). Cursor only: the other hosts have no such
  // records. Its chips and rows are not .btn.
  const kin = host === "cursor" ? el("div", { class: "kin", id: "kin", hidden: true, role: "group", "aria-label": "子任务、终端和侧聊" }) : null;
  state.kin = kin;
  // the queue and those chips stay put while the thread scrolls
  state.sendReceipts = el("section", { class: "send-receipts", hidden: true, "aria-label": "排队消息" });
  if (host === "codex" && Array.isArray(cached?.receipts)) {
    for (const receipt of cached.receipts.slice(-store.MAX_QUEUE)) {
      if (typeof receipt?.text !== "string" || receipt.text.length > store.MAX_DRAFT) continue;
      const node = el("div", { class: "bubble user", "data-echo": "1" }, receipt.text);
      state.echoes.push({ text: receipt.text, after: receipt.after, node });
      if (receipt.status === "queued") queueEcho(state, node, { item_id: receipt.queueId, codex_queue: receipt.nativeQueue });
      else paintEchoState(node, receipt.status === "sent" ? "sent" : "uncertain");
    }
    settleEchoes(state, cached.bubbles);
    restoreEchoes(state);
  }
  const dock = el("div", { class: "thread-dock" }, ...[queueBox, state.sendReceipts, kin].filter(Boolean));
  // the way down to messages that came while the reader was further up: over the end of the thread, gone once he
  // is at its newest line
  const subs = host === "cursor" ? el("div", { id: "subagents", hidden: true }) : null;
  state.subs = subs;
  const scroller = el("div", { class: "conversation-scroll" }, older, thread, subs, state.tail.steps, state.tail.row);
  const below = el("button", { class: "btn small new-below", type: "button", hidden: true, onclick: () => revealNewest(thread, true) }, "新消息");
  state.below = below;
  // a reader at the newest line stays there when the scroller gets shorter:
  // the field grew, or the phone turned. Noted before the size changes, so a
  // shorter screen does not leave the last line under the composer.
  let followEnd = true;
  scroller.addEventListener("scroll", () => {
    followEnd = nav.atEnd(scroller);
    if (!below.hidden && followEnd) hideBelow(state);
  }, { passive: true });
  const followResize = new ResizeObserver(() => {
    if (followEnd) revealNewest(thread);
  });
  followResize.observe(scroller);
  followResize.observe(dock);
  followResize.observe(composer);
  if (lockedNote) followResize.observe(lockedNote);
  // replaceChildren turns a null into the text "null": only the parts this host has
  view().replaceChildren(
    ...[
      header,
      scroller,
      el("div", { class: "new-below-bar" }, below),
      asksBox,
      askLive,
      moltenBox,
      dock,
      composer,
      lockedNote,
    ].filter(Boolean),
  );
  paintShareMark();
  if (thread.children.length) metrics.mark("shown");
  // The status line was painted before this view existed (render does it first). While the node is away it says
  // since when this conversation's content is, which only the view knows, and the strip stands over what the
  // cache just painted: paint it again now.
  showStatus();
  if (text.value) grow(); // a draft was put back: the box takes its height
  // whether a turn runs: the thread's own word where the cache kept it later than the list's row, else the row's
  setGenerating(state, preferThread ? cached.generating === true : !!known?.generating);
  // the queue as it was last seen, until the node's is read
  if (h.queue && cached?.queue) renderQueue(state, { items: (cached.queue.items || []).map((it) => ({ item_id: it.id, preview: it.preview, model: it.model })), cursor_items: cached.queue.cursor }, cached.queue.count);
  // the side chats still open, and the way back to the parent, as last read
  if (kin && cached?.related) renderKin(state, cached.related);
  // where the reader was a moment ago if he had scrolled up (nav.js keeps it a few minutes), else the newest
  state.place = nav.recall(readKey(state));
  showPlace(state);
  void picker?.refresh().then(() => { if (text.isConnected) short?.paint(); });

  const submitMessage = (immediate, previous = null, sendMode = "") => {
    if (current !== state || state.missing || state.followupsLocked || send.disabled) return;
    const selection = previous?.selection ?? state.modeRevision;
    busy(send, async () => {
      const typed = previous?.typed ?? text.value;
      const t = previous?.body ?? (short ? short.take() : typed);
      if (!previous && pics?.uploading()) throw new Error("图片还在上传，传完再发");
      if (!previous && pics?.failed()) throw new Error("有图片没传上去：点它重试，或去掉它");
      if (!t.trim()) throw new Error(pics?.count() ? "图片要配一句话才能发" : "先写点内容");
      const attached = previous?.attached ?? pics?.ids() ?? [];
      const choice = previous?.choice ?? { ...(picker ? picker.choice() : {}), ...(attached.length ? { attachments: attached } : {}) };
      const fallback = previous?.row ?? composer.querySelector(".live-send-fallback:not([data-previous])");
      if (!previous) fallback?.remove();
      conn.cancel(draftLaterKey);
      // The host's own row is written after the turn has started, so the live line would otherwise be the
      // first thing on screen. The line goes to the right now; a send that does not go out takes it back.
      // The draft that comes back is what was typed, shortcode included.
      holdDraft = previous ? null : typed;
      const sentText = typed.trim();
      state.lastAcceptedSend = { text: sentText, at: Date.now() };
      if (link.node.id) rememberAcceptedComposerSend(link.node.id, host, id, sentText);
      const echo = placeEcho(state, t);
      if (!previous) {
        text.value = "";
        short?.hide();
        grow();
      }
      let r;
      try {
        r = await hostCall(link, host, "send", { id, text: t, ...choice, ...(immediate ? { immediate: true } : {}), ...(sendMode ? { send_mode: sendMode } : {}), ...(h.cursorQueue ? { with_cursor: true } : {}) });
      } catch (err) {
        if (host === "codex" && !echo.hasAttribute("data-echo")) {
          fallback?.remove();
          holdDraft = null;
          pics?.sent(attached);
          saveDraft();
          return;
        }
        if (err?.maybeDelivered || (host === "codex" && /may have gone out/i.test(nodeRaw(err)))) {
          fallback?.remove();
          paintEchoState(echo, "uncertain");
          keepThread(state, true);
          holdDraft = null;
          saveDraft();
          throw new Error("发送状态待确认，请先查看对话，避免重复发送");
        }
        dropEcho(state, echo);
        holdDraft = null;
        state.lastAcceptedSend = null;
        if (link.node.id) forgetAcceptedComposerSend(link.node.id, host, id);
        const blocked = immediate && host === "codex" && err?.code === "unavailable" &&
          /^Codex (cannot steer this turn|live input requires a shared desktop|is still starting the previous turn); nothing was sent$/.test(nodeRaw(err));
        const separate = !!previous || !!text.value || (pics?.count() ?? 0) !== attached.length ||
          attached.some(id => !pics?.ids().includes(id));
        if (!separate && !previous) {
          text.value = typed;
          grow();
          short?.paint();
          saveDraft();
        }
        if ((blocked || (mode && separate && !previous)) && current === state) {
          const reason = !blocked ? "这条未发出" : nodeRaw(err).includes("shared desktop") ? "Codex 桌面端未共享，暂时无法插话"
            : nodeRaw(err).includes("cannot steer") ? "当前轮次不能插话" : "上一条还在启动，请稍后再试";
          const pending = separate ? { typed, body: t, attached, choice, selection } : null;
          const enqueue = el("button", { type: "button", class: "btn small", onclick: () => blocked ? submitMessage(false, pending, "queue") : submitMessage(immediate, pending, sendMode) }, blocked ? "改为排队" : "重试");
          const preview = separate ? el("span", { class: "pending-preview", title: typed }, attached.length ? `[${attached.length} 张图片] ${typed}` : typed) : null;
          const row = el("div", { class: "live-send-fallback", role: "status", "data-previous": separate }, el("span", {}, reason, preview), enqueue);
          if (pending) {
            pics?.sent(attached);
            pending.row = row;
            row.append(iconButton(el("button", { type: "button", class: "btn small", onclick: () => row.remove() }), "close", "关闭未发送提示"));
          }
          if (previous?.row.isConnected) previous.row.replaceWith(row);
          else text.before(row);
          return;
        }
        if (err?.code === "unavailable" && /follow-ups aren't available/i.test(nodeRaw(err))) {
          // the node judged it at the send: the page learns it before its next read
          if (state.related?.kind === "subagent") paintFollowups(state, { related: state.related, followups: false });
          throw new Error("这个子 agent 不接受后续消息");
        }
        const why = pictureRefused(err, attached, host) || modelRefused(err, choice, host);
        if (why) throw new Error(why);
        if (host !== "cursor") throw hostError(host, err);
        throw err;
      }
      const queued = !!r?.queued;
      if (mode && selection === state.modeRevision) state.resetSendMode();
      fallback?.remove();
      state.resumable = false; // the message is the next turn
      if (queued && host === "codex") queueEcho(state, echo, r);
      else if (queued) dropEcho(state, echo);
      else paintEchoState(echo, "sent");
      keepThread(state, true);
      // The field was cleared before the request. A visible shortcode now
      // belongs to the next draft, not to the send being acknowledged.
      if (!text.value) short?.clear();
      holdDraft = null;
      conn.cancel(draftLaterKey);
      pics?.sent(attached);
      saveDraft(); // the send was accepted: its draft goes
      syncQuickReplies(state);
      if (link.node.id) store.restoreSent(localStorage, link.node.id, id);
      const said = r?.fallback === "steer"
        ? (queued ? "插不进去，已改为排队" : "插不进去，已改为停下当前回复再发出")
        : r?.how === "steer" ? "已插入当前回复"
        : r?.how === "stop" ? "已停下当前回复，这条接着发出"
        : r?.how === "queue" ? "已发出"
        : r?.cursor_queue ? "已在 Cursor 排队"
        : r?.codex_queue ? ""
        : r?.waiting_for_writer ? "已在 Tether 排队，桌面端释放对话后按所选设置发送"
        : queued ? `已排队，第 ${r.position} 位`
        : "已发送";
      const modelNote = picker && !previous ? picker.sent(queued, choice) : "";
      if (said) toast(said + modelNote);
      if (short && !short.mark.hidden) short.paint();
      if (h.queue) loadQueue(state);
      // a message that went at once reaches the host's history a moment later (Cursor's hooks say when); a queued
      // one shows once the node delivers it
      if (!queued) setTimeout(() => (host === "cursor" ? settleOpen(state) : pullNew(state)), host === "cursor" ? 1000 : 1200);
    });
  };
  send.addEventListener("click", () => {
    const selected = mode?.value || "";
    const immediate = selected === "follow" ? state.codexFollowUp !== "queue" : selected ? selected === "steer" : h.immediateSend;
    submitMessage(immediate, null, selected);
  });
  cont?.addEventListener("click", (e) => {
    if (state.missing || state.followupsLocked) return;
    busy(e.currentTarget, async () => {
      const choice = picker ? picker.choice() : {};
      let r;
      try {
        r = await link.call("agent.continue", { id, ...choice, with_cursor: true });
      } catch (err) {
        const why = modelRefused(err, choice, host);
        throw why ? new Error(why) : err;
      }
      // a Resume pressed on the window's card is no new turn: the choice waits for the next send
      const said = r.action === "resume" || !picker ? "" : picker.sent(!!r.queued, choice);
      toast((r.action === "resume" ? "已点 Resume" : r.queued ? `「继续」已排队，第 ${r.position} 位` : "已发送「继续」") + said);
      loadQueue(state);
    });
  });
  const stopTurn = (e) =>
    busy(e.currentTarget, async () => {
      const args = { id };
      if (host === "cursor" && state.runningTurn) args.turn = state.runningTurn;
      if (host === "claude") args.turn_id = state.runningTurn;
      let r;
      try {
        r = await hostCall(link, host, "stop", args);
      } catch (err) {
        // changed: that turn already finished and another began. not-running:
        // nothing is running. Both are a full read, so a page that leaves
        // running_turn_id out clears it and the stop button goes.
        // the bridge sends the word as the code, Molten as the message of a bad_request
        const said = err && (err.code === "bad_request" ? nodeRaw(err) : err.code);
        if (host === "cursor" && said === "changed") {
          toast("这一轮已结束，新的一轮没有停");
          settleOpen(state);
          return;
        }
        if (host === "cursor" && said === "not-running") {
          toast("现在没有在生成");
          setGenerating(state, false);
          settleOpen(state);
          return;
        }
        throw hostError(host, err);
      }
      if (r && (r.stopped || r.interrupted)) toast("已请求停止");
      else if (r && r.changed) {
        toast("这一轮已结束，新的一轮没有停");
        settleOpen(state);
      } else {
        toast("现在没有在生成");
        setGenerating(state, false); // the bar was out of date
      }
    });
  stop?.addEventListener("click", stopTurn);
  resume?.addEventListener("click", (e) => {
    if (state.missing || state.followupsLocked) return;
    busy(e.currentTarget, async () => {
      const choice = picker ? picker.choice() : {};
      try {
        await hostCall(link, host, "resume", { id, ...choice });
      } catch (err) {
        const why = modelRefused(err, choice, host);
        if (why) throw new Error(why);
        throw hostError(host, err);
      }
      state.resumable = false;
      slot();
      toast("已让它继续" + (picker ? picker.sent(false, choice) : ""));
      setTimeout(() => pullNew(state), 1200);
    });
  });
  state.stopTurn = stopTurn;
  // Older messages load by themselves when the reader nears the top (or pulls there when the thread is shorter
  // than the screen); a failed read says so once and is tried again on a later scroll, not at once.
  let olderFailedAt = -Infinity;
  const loadOlder = async (auto = false) => {
    // A shifted page paints before its cursor replaces the previous surface's.
    // The older read waits until that cursor is this surface's.
    if (state.missing || state.olderStale || older.hidden || older.dataset.state === "loading" || !state.nextBefore || conn.held()) return false;
    if (performance.now() - olderFailedAt < 3000) return false;
    older.dataset.state = "loading";
    const askedSource = state.source;
    const askedBefore = state.nextBefore;
    try {
      const page = await hostCall(link, host, "read", { id, before_rowid: state.nextBefore, limit: 40 });
      if (current !== state) return false;
      // The surface or the older cursor moved while this read was out.
      // Those rows belong to the cursor that asked, so they are left out.
      if (state.source !== askedSource || state.nextBefore !== askedBefore) return false;
      // A before-read that belongs to the other surface must not be inserted
      // into the thread this view already shows. The full read replaces it.
      if (sourceShift(state.source, page)) {
        void loadThread(state);
        return false;
      }
      // measured against the thread as it stands now, after the read: what
      // arrives is inserted above it, and the place on screen follows
      const height = scroller.scrollHeight;
      const top = scroller.scrollTop;
      delete older.dataset.state;
      restoreAnswered(state, page);
      fillAsks(state, page.bubbles);
      prependBubbles(thread, page.bubbles || []);
      state.olderTaken = true;
      state.nextBefore = page.next_before_rowid || 0;
      older.hidden = !state.nextBefore;
      // the message that was on screen stays where it was
      scroller.scrollTop = Math.max(0, top + Math.max(0, scroller.scrollHeight - height));
      return true;
    } catch (e) {
      olderFailedAt = performance.now();
      if (!auto && current === state) toast(conn.notConnected(e) ? conn.NOT_YET : "没加载到更早的消息，再往上滑会重试", conn.notConnected(e) ? undefined : "error");
      return false;
    } finally {
      delete older.dataset.state;
    }
  };
  // a first page that does not fill the scroller loads earlier pages (at most three) so a lone collapsed run is not the whole screen
  const fillOlder = async () => {
    for (let n = 0; n < 3; n++) {
      if (current !== state || older.hidden || !state.nextBefore) return;
      await new Promise((r) => requestAnimationFrame(r));
      if (current !== state) return;
      if (scroller.scrollHeight > scroller.clientHeight + 8) return;
      if (n > 0) {
        await new Promise((r) => setTimeout(r, 3000));
        if (current !== state || older.hidden || !state.nextBefore) return;
        if (scroller.scrollHeight > scroller.clientHeight + 8) return;
      }
      const before = state.nextBefore;
      if (!await loadOlder(true)) return;
      if (state.nextBefore === before) return;
    }
  };
  state.fillOlder = fillOlder;
  // only on the way up: the page's own jump to the newest message, in a short thread, also lands near the top
  const NEAR_TOP = 400;
  let lastTop = scroller.scrollTop;
  scroller.addEventListener("scroll", () => {
    const top = scroller.scrollTop;
    const up = top < lastTop;
    lastTop = top;
    if (up && top < NEAR_TOP) loadOlder();
  }, { passive: true });
  // a thread shorter than the screen does not scroll: a pull at the top asks for the earlier page
  let pulled = 0;
  let pulledAt = 0;
  const pullOlder = loadOlder;
  scroller.addEventListener("wheel", (e) => {
    const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaMode === 2 ? e.deltaY * scroller.clientHeight : e.deltaY;
    if (older.hidden || scroller.scrollTop > 1 || dy >= 0) {
      if (dy > 0 || scroller.scrollTop > 1) pulled = 0;
      return;
    }
    const now = performance.now();
    if (now - pulledAt > 500) pulled = 0;
    pulledAt = now;
    pulled += -dy;
    if (pulled < 64) return;
    pulled = 0;
    pullOlder();
  }, { passive: true });
  let pullY = null;
  scroller.addEventListener("touchstart", (e) => {
    const field = document.activeElement;
    if (e.touches.length !== 1 || older.hidden || scroller.scrollTop > 1 || field instanceof HTMLTextAreaElement || field instanceof HTMLInputElement) {
      pullY = null;
      return;
    }
    pullY = e.touches[0].clientY;
  }, { passive: true });
  scroller.addEventListener("touchmove", (e) => {
    if (pullY == null || scroller.scrollTop > 1) return;
    if (e.touches[0].clientY - pullY < 64) return;
    pullY = null;
    pullOlder();
  }, { passive: true });
  scroller.addEventListener("touchend", () => { pullY = null; }, { passive: true });
  scroller.addEventListener("touchcancel", () => { pullY = null; }, { passive: true });

  if (pendingOpen?.prompt && !thread.querySelector(".bubble.user")) placeEcho(state, pendingOpen.prompt);
  await loadThread(state);
}

// setGenerating takes a host's word that a conversation is mid-turn or not.
// It shows at the end of the thread: the live line says what runs, or
// Cursor's filler when the node says no more than this flag, and goes when
// the turn ends (liveTail in bubbles.js).
function setGenerating(state, on) {
  const was = state.generating;
  state.generating = !!on;
  tailDo(state, (tail) => tail.heard({ generating: state.generating }));
  if (was !== state.generating) {
    keepThread(state);
    syncQuickReplies(state);
  }
}

// tailDo changes the end of the thread (the live line, the steps of the turn
// under way) and keeps a reader who was at the newest line there.
function tailDo(state, change) {
  const scroller = state.thread.closest(".conversation-scroll");
  const atEnd = !!scroller && scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 48;
  change(state.tail);
  if (atEnd && current === state) revealNewest(state.thread);
}

// Folding pauses requests. Turning suggestions off also removes the whole row.
function quickPreference(key, fallback) {
  try { return (localStorage.getItem(key) ?? fallback) === "on"; } catch { return fallback === "on"; }
}
const suggestionKey = "tether.ui.suggestions";
const quickFoldKey = "tether.ui.quick-folded";
let suggestionsOn = quickPreference(suggestionKey, "on");
let quickFolded = quickPreference(quickFoldKey, "off");
let quickReplyAsk = null;
let suggestionInFlight = false;

function saveQuickPreference(key, value) {
  try { localStorage.setItem(key, value ? "on" : "off"); } catch { /* Apply for this page. */ }
}

function applySuggestions(on) {
  if (suggestionsOn === on) return;
  suggestionsOn = on;
  quickReplyAsk = null; // discard late results, including after toggling back on
  for (const toggle of document.querySelectorAll(".suggestion-toggle")) {
    toggle.setAttribute("aria-checked", String(on));
  }
  if (current) syncQuickReplies(current);
}

// Settings and a conversation can be open in different browser tabs.
window.addEventListener("storage", event => {
  if (event.key === suggestionKey && event.storageArea === localStorage) {
    applySuggestions(quickPreference(suggestionKey, "on"));
  }
});

function suggestionSwitch(id) {
  const control = el("button", { type: "button", id, class: "motion-toggle suggestion-toggle", role: "switch",
    "aria-label": "AI 建议", "aria-checked": String(suggestionsOn) },
    el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  control.addEventListener("click", () => {
    saveQuickPreference(suggestionKey, !suggestionsOn);
    applySuggestions(!suggestionsOn);
  });
  return control;
}

function quickControls(state, row) {
  const fold = el("button", { type: "button", class: "quick-caption", "aria-controls": "quick-list" });
  fold.addEventListener("click", () => {
    quickFolded = !quickFolded;
    saveQuickPreference(quickFoldKey, quickFolded);
    syncQuickReplies(state);
  });
  const toggle = suggestionSwitch("suggestions-inline");
  toggle.title = "关闭 AI 建议";
  const list = el("div", { class: "quick-list", id: "quick-list" });
  row.append(el("div", { class: "quick-header" }, fold,
    el("div", { class: "quick-mode" }, el("span", {}, "AI"), toggle)), list);
  return { fold, list };
}

// One decision per assistant reply. Until the request settles, the header
// is usable but there are no temporary chips for a finger to land on.
function syncQuickReplies(state) {
  if (!state?.quickControls || current !== state) return;
  const row = state.quickReplies;
  const { fold, list } = state.quickControls;
  const denied = state.link.denied;
  const enabled = suggestionsOn && !denied?.has("unauthorized:reply.suggest") && !denied?.has("unsupported:reply.suggest");
  const plain = enabled ? lastAssistantPlain(state.thread) : "";
  if (!plain || state.text.value.trim() || state.pics?.count() || state.tail?.working || state.generating || state.followupsLocked || state.missing) {
    row.hidden = true;
    list.replaceChildren();
    state.quickPaint = null;
    return;
  }
  const key = `${state.link.node.id}\0${state.host}\0${state.id}\0${plain}`;
  if (quickReplyAsk?.key !== key) quickReplyAsk = { key, done: false, retries: 0, waiting: false, replies: [] };
  const ask = quickReplyAsk;
  const pending = !ask.done;
  const replies = ask.replies;
  const onPick = (label) => {
    if (!label || !suggestionsOn || row.hidden || current !== state || state.missing || state.followupsLocked || ask !== quickReplyAsk || quickFolded) return;
    state.text.value = label;
    state.text.dispatchEvent(new Event("input", { bubbles: true }));
    growComposer(state.text);
    state.composer?.querySelector(".send-button")?.click();
  };
  const held = state.quickReplyHolding || Date.now() < state.quickReplyHoldUntil;
  if (!held || quickFolded || (!pending && !replies.length)) {
    const show = !pending && !quickFolded && replies.length > 0;
    const label = pending && !quickFolded ? "正在生成建议…" : "AI 建议";
    fold.setAttribute("aria-expanded", String(!quickFolded));
    fold.setAttribute("aria-label", quickFolded ? "展开 AI 建议" : "收起 AI 建议");
    if (fold.textContent !== label) fold.replaceChildren(uiIcon("sparkle"), label, uiIcon("chevron"));
    list.hidden = !show;
    if (!show) {
      list.replaceChildren();
      state.quickPaint = null;
    } else if (state.quickPaint !== replies) {
      paintQuickReplies(list, replies, onPick);
      state.quickPaint = replies;
    }
    row.hidden = !pending && (quickFolded ? !replies.length : !list.childElementCount);
  }
  if (!pending || quickFolded || suggestionInFlight || ask.waiting) return;
  suggestionInFlight = true;
  const again = () => { if (current) syncQuickReplies(current); };
  void guardedCall(state.link, "reply.suggest", { host: state.host, id: state.id }, false)
    .then((body) => {
      if (quickReplyAsk !== ask) return;
      if (body?.busy && ask.retries < 3) {
        ask.retries++;
        ask.waiting = true;
        setTimeout(() => {
          ask.waiting = false;
          if (quickReplyAsk === ask) again();
        }, 3000);
        return;
      }
      if (!body?.busy && !body?.reason && Array.isArray(body?.replies)) {
        const replies = body.replies.filter((s) => typeof s === "string" && s.trim());
        if (replies.length) ask.replies = replies;
      }
    })
    .catch(() => { ask.replies = []; }) // Suggestions are optional; do not invent a reply on failure.
    .finally(() => {
      suggestionInFlight = false;
      if (!ask.waiting) ask.done = true;
      again();
    });
}

function growComposer(text) {
  if (!text) return;
  text.style.height = "auto";
  const max = parseFloat(getComputedStyle(text).maxHeight);
  const cap = Number.isFinite(max) && max > 0 ? max : Math.round(window.innerHeight / 4);
  text.style.height = Math.min(text.scrollHeight + text.offsetHeight - text.clientHeight, cap) + "px";
}

// liveChanged follows the live line: the composer's send button is stop
// while it shows and nothing is typed, and a screen reader is told once that
// a turn began.
function liveChanged(state, working) {
  const spoken = working || !!state.generating; // a reply can be on screen with the line put away
  if (working && state.genBar.hidden) motionOnce(state.tail.row, "motion-item"); // the line just came on
  state.genBar.hidden = !spoken;
  // what a screen reader hears of the turn claims "now" like the line itself: it rests with it while the node is away (conn.js)
  state.genBar.toggleAttribute("data-live", spoken);
  state.slot?.();
  syncQuickReplies(state);
  // the cache remembers whether the turn ran (for a host that tells it by its events only, too)
  if (state.keptWorking !== working) {
    state.keptWorking = working;
    keepThread(state);
  }
}

// threadSignature is what a list of bubbles shows, as one string.
function askSig(ask) {
  if (!ask || typeof ask !== "object") return "";
  try { return JSON.stringify({ id: ask.id, title: ask.title, skipped: ask.skipped, truncated: ask.truncated, questions: ask.questions }); }
  catch { return ""; }
}

function threadSignature(bubbles) {
  return bubbles.map((b) => [b.role, b.role === "assistant" ? b.rowid || "" : "", b.text || "", b.truncated ? "…" : "", b.tool?.name || "", b.tool?.summary || "", b.tool?.status || "", askSig(b.tool?.ask)].join("\u0001")).join("\u0002");
}

function askRecordFromAnswer(ask, args) {
  const skipped = args?.skip === true;
  const picked = args?.answers && typeof args.answers === "object" ? args.answers : {};
  const other = args?.other && typeof args.other === "object" ? args.other : {};
  const questions = (Array.isArray(ask.questions) ? ask.questions : []).map((q) => {
    const rec = { prompt: typeof q.prompt === "string" ? q.prompt : "" };
    if (skipped) return rec;
    const ids = new Set(Array.isArray(picked[q.id]) ? picked[q.id] : []);
    const labels = [];
    for (const o of Array.isArray(q.options) ? q.options : []) {
      if (o && o.id !== "__freeform_other__" && ids.has(o.id) && typeof o.label === "string" && o.label) labels.push(o.label);
    }
    rec.answers = labels;
    if (typeof other[q.id] === "string" && other[q.id]) rec.other = other[q.id];
    return rec;
  });
  return { id: ask.tool_call_id, title: typeof ask.title === "string" ? ask.title : "", questions, skipped };
}

// An answer sent from here shows in the thread at once, where the history
// will show it. Cursor's window stores a form's record on its row; Molten
// stores the row by its tool's name only, so the page puts its own record of
// the answer on that row: the newest unanswered one of the turn when the row
// is already on the page, else the first that comes after (floor). Until a
// paint puts it on its row, the record stands at the end of the thread.
const isAskTool = (b, host) => b?.role === "tool" && !!b.tool && b.rowid > 0 && toolKind(host, b.tool.name) === "askQuestion";
const isOpenAsk = (b, host) => isAskTool(b, host) && !b.tool.ask;

// deviceGrant is whether this device holds a by-name action. A node that
// does not say (no grants on cursor.status) is treated as allowed; the
// action itself still refuses.
function deviceGrant(action) {
  const g = cur()?.cursor?.grants;
  if (!g || typeof g !== "object") return true;
  return g[action] === true;
}

// pageDevice is this phone. A conversation view also binds the name state,
// so a card or a queue row reads the device through this function.
function pageDevice() {
  return state && state.device && state.device.id ? state.device.id : "";
}

// restoreAnswered puts answers the node remembered back on their rows. The
// node's row is the session's head when the answer went out, a turn's
// start: the question is the first open one after it, in that turn or the
// one the head did not list yet. A record with no row, or whose question is
// not on the page, is not drawn at the end; it waits for its row to be read.
function restoreAnswered(state, page) {
  if (!state || !Array.isArray(page?.answered)) return;
  for (const a of page.answered) {
    if (!a?.ask || typeof a.ask.tool_call_id !== "string" || !a.ask.tool_call_id) continue;
    if (!(typeof a.row === "number" && a.row > 0)) continue;
    if (state.askDrafts?.some((d) => d.id === a.ask.tool_call_id)) continue;
    const rec = askRecordFromAnswer(a.ask, a.args || {});
    if (!state.askDrafts) state.askDrafts = [];
    state.askDrafts.push({ id: rec.id, rec, floor: a.row, ceil: a.row + 2 * 1024, row: 0, node: null });
  }
}

function placeAskDraft(state, ask, args) {
  if (!state || !ask) return;
  const rec = askRecordFromAnswer(ask, args);
  if (!state.askDrafts) state.askDrafts = [];
  state.askDrafts = state.askDrafts.filter((d) => {
    if (d.id === rec.id) {
      d.node?.remove();
      return false;
    }
    return true;
  });
  const kept = state.kept || [];
  const taken = new Set(state.askDrafts.map((d) => d.row).filter(Boolean));
  let floor = kept.length ? 0 : state.lastRow || 0;
  for (const b of kept) if (b.role === "user" && b.rowid > floor) floor = b.rowid;
  const open = kept.filter((b) => isOpenAsk(b, state.host) && b.rowid > floor && !taken.has(b.rowid));
  const draft = { id: rec.id, rec, floor, row: 0, node: askDoneNode(rec, { draft: true }) };
  if (open.length) draft.row = open[open.length - 1].rowid;
  else for (const b of kept) if (isAskTool(b, state.host) && b.rowid > draft.floor) draft.floor = b.rowid;
  state.askDrafts.push(draft);
  state.thread.querySelector(":scope > .empty")?.remove();
  state.thread.append(draft.node);
  revealNewest(state.thread);
  // The answer's height is not known until it has been laid out.
  const reveal = () => { if (current === state && state.thread?.isConnected) revealNewest(state.thread); };
  requestAnimationFrame(() => requestAnimationFrame(reveal));
  if (draft.row) settleOpen(state); // the row is on the page: the read that follows paints the answer on it
}

// fillAsks puts the page's records of answers on the rows they answered
// (see placeAskDraft), in place in bubbles, before they are painted or kept.
function fillAsks(state, bubbles) {
  const drafts = state?.askDrafts || [];
  if (!drafts.length || !bubbles?.length) return;
  const taken = new Set(drafts.map((d) => d.row).filter(Boolean));
  for (const b of bubbles) {
    if (!isOpenAsk(b, state.host)) continue;
    let d = drafts.find((x) => x.row === b.rowid);
    if (!d && !taken.has(b.rowid)) {
      d = drafts.find((x) => !x.row && b.rowid > x.floor && !(x.ceil && b.rowid >= x.ceil));
      if (d) {
        d.row = b.rowid;
        taken.add(b.rowid);
      }
    }
    if (!d) continue;
    b.tool = { ...b.tool, ask: d.rec };
    d.node?.remove();
    d.node = null;
  }
}

// keptAsks are the records a cached Molten thread already carries on its rows.
function keptAsks(bubbles, host) {
  return (bubbles || []).filter((b) => isAskTool(b, host) && b.tool.ask).map((b) => ({ id: typeof b.tool.ask.id === "string" ? b.tool.ask.id : "", rec: b.tool.ask, floor: 0, row: b.rowid, node: null }));
}

// dropAskDrafts lets go of the page's records the history now holds itself.
function dropAskDrafts(state, bubbles) {
  if (!state?.askDrafts?.length) return;
  const own = new Set(state.askDrafts.map((d) => d.rec));
  const seen = new Set();
  for (const b of bubbles || []) {
    const ask = b.tool?.ask;
    if (ask && !own.has(ask) && typeof ask.id === "string" && ask.id) seen.add(ask.id);
  }
  state.askDrafts = state.askDrafts.filter((d) => {
    if (seen.has(d.id)) {
      d.node?.remove();
      return false;
    }
    return true;
  });
}

// A turn stopped while this page watched it says so where it stopped: before
// the next turn's message, or at the end. A stop the node remembered comes
// back on the read (restoreStops). A stop is the turn of the last message
// read (user), or, while a line just sent is not read yet, of the first
// message after the rows read by then (after).
// A remembered stop sits at its row (the session's head when it stopped):
// before the first message read at or past it. One without a row has no
// place and is not drawn.
function restoreStops(state, page) {
  if (!state || state.stopsFromNode || !Array.isArray(page?.stops)) return;
  const marks = page.stops.filter((s) => s && s.reason === "interrupted" && Number(s.row) > 0);
  if (!marks.length) return;
  state.stopsFromNode = true;
  if (!state.stops) state.stops = [];
  for (const m of marks) state.stops.push({ row: Number(m.row), user: Number(m.row) - 1, after: 0 });
  paintStops(state);
}

function noteStop(state) {
  let user = 0;
  for (const b of state.kept || []) if (b.role === "user" && b.rowid > user) user = b.rowid;
  const waiting = state.echoes.some((e) => e.node.isConnected);
  if (!state.stops) state.stops = [];
  state.stops.push({ user: waiting ? 0 : user, after: state.lastRow || 0 });
  paintStops(state);
}

function clearStops(thread) {
  for (const n of thread.querySelectorAll(":scope > .turn-stopped")) n.remove();
}

function paintStops(state) {
  const { thread } = state;
  clearStops(thread);
  if (!state.stops?.length) return;
  const users = (state.kept || []).filter((b) => b.role === "user" && b.rowid > 0).map((b) => b.rowid);
  const shown = [...thread.querySelectorAll(":scope > .bubble.user:not([data-echo])")];
  const tail = thread.querySelector(":scope > [data-echo], :scope > .ask-done[data-draft]");
  const rows = (state.kept || []).map((b) => Number(b.rowid) || 0).filter((r) => r > 0);
  const first = rows.length ? Math.min(...rows) : 0;
  for (const s of state.stops) {
    if (!s.user) s.user = users.find((r) => r > s.after) || 0;
    if (!s.user) continue;
    const later = users.filter((r) => r > s.user).length;
    if (s.row) {
      // before what was read, or followed by messages and no line of the owner's: no place to stand
      if (!first || s.row <= first) continue;
      if (!later && rows.some((r) => r >= s.row)) continue;
    }
    const before = later ? shown[shown.length - later] : tail;
    if (later && !before) continue;
    if ((before ? before.previousElementSibling : thread.lastElementChild)?.classList.contains("turn-stopped")) continue;
    thread.insertBefore(el("p", { class: "turn-stopped", role: "note" }, "已停止"), before || null);
  }
}

function restoreAskDrafts(state) {
  for (const d of state.askDrafts || []) if (d.node && !d.node.isConnected) state.thread.append(d.node);
}

function refreshAskRecord(state, id) {
  settleOpen(state);
  setTimeout(() => {
    if (current !== state) return;
    const kept = (state.kept || []).some((b) => b.tool?.ask?.id === id);
    const painted = [...state.thread.querySelectorAll(".ask-done")].some((n) => n.dataset.ask === id && !n.hasAttribute("data-draft"));
    if (!kept && !painted) settleOpen(state);
  }, 2000);
}

// placeEcho puts a line the person just sent on the right, before the host has
// written it down. after is the last row already shown; null until the first
// read lands, so that read's older rows are not taken for this line.
function placeEcho(state, text) {
  const node = el("div", { class: "bubble user", "data-echo": "1" }, text);
  state.thread.querySelector(":scope > .empty")?.remove();
  state.thread.append(node);
  state.echoes.push({ text, node, after: state.loaded ? state.lastRow || 0 : null });
  paintEchoState(node, "sending");
  keepThread(state, true);
  motionOnce(node, "motion-item");
  revealNewest(state.thread);
  return node;
}

function dropEcho(state, node) {
  node.remove();
  state.echoes = state.echoes.filter((e) => e.node !== node);
  if (state.sendReceipts) state.sendReceipts.hidden = !state.sendReceipts.children.length;
  keepThread(state);
}

function paintEchoState(node, status) {
  if (!node.hasAttribute("data-echo")) return;
  node.dataset.sendState = status;
  node.setAttribute("aria-busy", String(status === "sending" || status === "queued"));
  node.title = {
    sending: "发送中",
    queued: "已在 Codex 排队，等待回显",
    sent: "已发送，等待会话记录",
    uncertain: "发送状态待确认，请勿重复发送",
  }[status] || "";
}

function queueEcho(state, node, receipt) {
  const echo = state.echoes.find(entry => entry.node === node);
  if (!echo || !state.sendReceipts) return;
  echo.queueId = receipt.item_id || "";
  echo.nativeQueue = receipt.codex_queue === true;
  echo.queued = true;
  node.dataset.submission = echo.queueId;
  if (echo.nativeQueue) {
    paintEchoState(node, "queued");
    for (const delay of [1200, 4000]) {
      setTimeout(() => {
        if (current === state && state.loaded && state.link.ready && state.echoes.includes(echo)) pullNew(state);
      }, delay);
    }
    return;
  }
  node.className = "queue-receipt";
  node.removeAttribute("data-send-state");
  node.removeAttribute("aria-busy");
  node.title = "";
  node.replaceChildren(
    el("span", { class: "queue-receipt-label" }, "已排队"),
    el("p", { class: "text" }, echo.text),
  );
  state.sendReceipts.append(node);
  state.sendReceipts.hidden = false;
  motionOnce(node, "motion-item");
}

function restoreEchoes(state) {
  for (const echo of state.echoes) {
    const target = echo.queued && !echo.nativeQueue ? state.sendReceipts : state.thread;
    if (!echo.node.isConnected && target) target.append(echo.node);
  }
  if (state.sendReceipts) state.sendReceipts.hidden = !state.sendReceipts.children.length;
}

// armEchoes starts the wait for a later row once the first read has said how
// far the history went without this line.
function armEchoes(state) {
  for (const e of state.echoes) if (e.after == null) e.after = state.lastRow || 0;
}

// settleEchoes drops a shown line once the history has that send. loose also
// takes the next new user row when the host did not store the text as typed.
function settleEchoes(state, bubbles, loose = false) {
  if (!state.echoes.length || !bubbles?.length) return;
  loose = loose && state.host !== "codex";
  const taken = new Set();
  const used = new Set();
  const confirmed = new Map();
  const claim = (bi, ei) => {
    used.add(bi);
    taken.add(ei);
    const bubble = bubbles[bi];
    const echo = state.echoes[ei];
    if (state.host !== "codex" || echo.node.parentElement !== state.thread) return;
    confirmed.set(bubble, echo.node);
  };
  const textOf = (b) => (typeof b.text === "string" ? b.text.trim() : "");
  bubbles.forEach((b, bi) => {
    if (b.role !== "user" || typeof b.rowid !== "number") return;
    const text = textOf(b);
    const ei = state.echoes.findIndex((e, n) => !taken.has(n) && e.after != null && b.rowid > e.after && e.text.trim() === text);
    if (ei >= 0) claim(bi, ei);
  });
  bubbles.forEach((b, bi) => {
    if (used.has(bi) || b.role !== "user") return;
    const text = textOf(b);
    if (!text) return;
    const ei = state.echoes.findIndex((e, n) => !taken.has(n) && e.after == null && e.text.trim() === text);
    if (ei >= 0) claim(bi, ei);
  });
  if (loose) {
    bubbles.forEach((b, bi) => {
      if (used.has(bi) || b.role !== "user" || typeof b.rowid !== "number") return;
      const ei = state.echoes.findIndex((e, n) => !taken.has(n) && e.after != null && b.rowid > e.after);
      if (ei >= 0) claim(bi, ei);
    });
  }
  for (let i = state.echoes.length - 1; i >= 0; i--) {
    if (!taken.has(i)) continue;
    state.echoes[i].node.remove();
    state.echoes.splice(i, 1);
  }
  if (state.sendReceipts) state.sendReceipts.hidden = !state.sendReceipts.children.length;
  if (taken.size) keepThread(state);
  return confirmed;
}

// loadThread subscribes to the open conversation and reads its last page,
// both at once, and paints the page in place of what the cache showed.
// Before the link is up (the page opened on a conversation), the cache
// stays and prime() calls again after the node's hello; any other failure
// shows in place of an empty thread, or as a toast over a cached one.
async function loadThread(state) {
  const { id, host, link, thread, older } = state;
  if (current !== state || state.missing) return;
  if (!link.ready) {
    if (!thread.children.length) thread.replaceChildren(el("p", { class: "empty page-empty" }, "还没连上电脑"));
    return;
  }
  try {
    const seq = state.seq;
    const watching = link.watch(id).then(() => null, (e) => e);
    const args = { id, limit: 40 };
    // the person opened it: Cursor puts out its blue dot too (not for catching up, prefetching, older pages)
    if (host === "cursor" && !state.seenSent) args.seen = true;
    const page = await hostCall(link, host, "read", args);
    state.seenSent = true;
    const unwatched = await watching;
    if (unwatched) throw unwatched;
    if (current !== state) return;
    const bubbles = page.bubbles || [];
    // A source change drops what this view kept of the previous surface,
    // including a cache painted before the read. The row cursor and the cache
    // stay with the source noteMoltenRead has taken: a full read an event
    // overtook paints, and leaves both for the full read that follows.
    const shifting = sourceShift(state.source, page);
    if (shifting) {
      state.paintedSig = null;
      state.olderStale = true;
      state.askDrafts = state.askDrafts.filter((d) => d.node); // rows of the other surface
    }
    // A page that says what the cache already painted is not painted again: a run the person opened
    // would close, and the older messages they loaded meanwhile would go.
    dropAskDrafts(state, bubbles);
    restoreAnswered(state, page);
    fillAsks(state, bubbles);
    const sig = threadSignature(bubbles);
    const changed = sig !== state.paintedSig || !thread.children.length;
    const confirmed = settleEchoes(state, bubbles, true);
    if (changed) {
      state.tail.caughtUp(); // the page read is the history as it stands: steps shown ahead of it are in it, or gone
      thread.replaceChildren(...groupNodes(bubbles, host, confirmed));
      markTurnEnds(thread);
      if (bubbles.length === 0) thread.append(el("p", { class: "empty page-empty" }, "这个对话还没有已保存的消息"));
      restoreEchoes(state);
      restoreAskDrafts(state);
      if (state.echoes.some((e) => e.node.isConnected) || state.askDrafts?.some((d) => d.node?.isConnected)) thread.querySelector(":scope > .empty")?.remove();
      state.paintedSig = sig;
      state.olderTaken = false;
    }
    paintPartial(thread, page, true);
    paintOfflineNote(thread, page, state.host);
    paintSendPending(thread, page, true);
    metrics.mark("shown");
    if (!shifting) state.lastRow = page.next_after_rowid || 0;
    state.loaded = true;
    state.threadReady = true;
    armEchoes(state); // a line sent before this read waits for a later row, not for one already on the page
    // from here on an event is news (unheard): what came before is in this read, or was never saved yet
    state.readAt = Date.now();
    thread.dataset.loaded = "true";
    if (!shifting && (changed || !state.olderTaken)) {
      state.nextBefore = page.next_before_rowid || 0;
      older.hidden = !state.nextBefore;
      state.olderStale = false;
    }
    syncState(state, page, seq, true);
    const committed = !shifting || !sourceShift(state.source, page);
    if (shifting && committed) {
      state.lastRow = page.next_after_rowid || 0;
      if (changed || !state.olderTaken) {
        state.nextBefore = page.next_before_rowid || 0;
        older.hidden = !state.nextBefore;
        state.olderStale = false;
      }
    }
    // the cache takes the page as read, and the time: the view is in step with the node as of now
    if (committed) {
      state.syncedAt = Date.now();
      keptBubbles(state, bubbles, page.next_before_rowid || 0);
      keepThread(state, true);
    }
    restoreStops(state, page);
    paintStops(state);
    // the reader's place once more, over what the read painted (or the newest, as before); from here on the
    // thread is his to scroll
    if (changed || !state.place) showPlace(state);
    state.place = null;
    if (hostOf(host).queue) loadQueue(state);
    // the first page names side chats and subagents; a later page does not. Every page names the terminals.
    if (host === "cursor") {
      state.terminals = terminalsOf(page.terminals);
      // a first page without related has none: the last side chat was closed
      renderKin(state, page.related || null);
      paintFollowups(state, page);
      if (committed) keepThread(state);
    }
    showReply(state, page);
    // the read and the subscription went out together: a bubble saved
    // between the read and the subscription taking effect has no event,
    // so one more read by after_rowid picks it up
    pullNew(state);
    // A source the read has not committed still owns the older cursor.
    // Filling from it would ask for the previous surface's earlier page.
    if (committed && typeof state.fillOlder === "function") void state.fillOlder();
  } catch (e) {
    if (current !== state) return;
    if (conversationGone(e)) {
      // a conversation started a moment ago may not be on disk yet: an id that
      // is well formed is asked again a few times before it counts as missing
      const malformed = /invalid\b.*conversation id/i.test(nodeRaw(e));
      if (!malformed && (state.goneTries || 0) < 4) {
        state.goneTries = (state.goneTries || 0) + 1;
        setTimeout(() => { if (current === state && !state.loaded && !state.missing) void loadThread(state); }, 1500);
        return;
      }
      markMissing(state);
      return;
    }
    // for Codex and Kiro, hosts.js has said in the error what to do about a refusal
    const kept = host !== "cursor" && (e.code === "unauthorized" || e.code === "unsupported");
    const said = kept ? e.message : errorText(e);
    const raw = kept ? "" : errorRawMuted(e);
    if (thread.querySelector(".bubble")) toast(said, "error", raw);
    else {
      const p = el("p", { class: "empty" }, said);
      if (raw) p.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
      thread.replaceChildren(p);
    }
  }
}

// markMissing replaces the thread when this id is not a conversation. The
// composer goes away with it: send, 让它继续, and the model chip are not
// offered for a conversation the computer does not have. A real empty
// conversation never comes through here. Later reads (a retry, a reconnect,
// a list event) see state.missing and stop.
function markMissing(state) {
  state.missing = true;
  if (state.composer) state.composer.hidden = true;
  for (const sel of [".send-button", ".cont-button", "#msg"]) {
    const b = state.composer?.querySelector(sel);
    if (b) b.disabled = true;
  }
  state.thread.replaceChildren(
    el("p", { class: "empty page-empty" }, "这个对话已经不在电脑上了"),
    el("p", { class: "hint" }, el("a", { href: "#/" }, "返回对话列表")),
  );
}

// renderKin paints Cursor's chips above the composer: the subagents at work,
// the terminals left running, the side chats. A chip opens its list in a
// panel over the chips, in the queue's place, and × (or the chip again)
// closes it; a conversation row then covers this one. 主对话, in the header,
// returns to the parent. 返回 still leaves for the list, because covering a
// conversation does not stack it.
function renderKin(state, related) {
  if (!state.kin) return;
  if (related !== undefined) state.related = related || null;
  const rel = state.related;
  if (rel?.title) {
    state.link.titles.set(convKey(state.host, state.id), rel.title);
    const h1 = state.header?.querySelector("h1");
    if (h1) h1.textContent = rel.title;
  }
  paintMainSwitch(state, rel);
  const items = kinItems(rel, state.terminals);
  const box = state.kin;
  if (!items.length) {
    box.hidden = true;
    box.replaceChildren();
    state.kinOpen = "";
    state.kinShown = "";
    kinDismiss(state, false);
    return;
  }
  box.hidden = false;
  // Cursor's chips, in its order and words: the subagents at work, the terminals left running, the side chats
  const plural = (n, word) => `${n} ${word}${n > 1 ? "s" : ""}`;
  const kinds = [
    { kind: "subagent", list: items.filter((it) => it.kind === "subagent"), chip: (n) => `Working ${n}`, head: (n) => `${n} Working`, mark: workDots },
    { kind: "terminal", list: items.filter((it) => it.kind === "terminal"), chip: (n) => plural(n, "Terminal"), head: (n) => `${plural(n, "Terminal")} Running`, mark: () => uiIcon("terminal") },
    { kind: "side", list: items.filter((it) => it.kind === "side"), chip: (n) => plural(n, "Side Chat"), head: (n) => plural(n, "Side Chat"), mark: null },
  ].filter((k) => k.list.length);
  if (!kinds.some((k) => k.kind === state.kinOpen)) state.kinOpen = "";
  const chips = el("div", { class: "dock-chips" }, ...kinds.map((k) => el("button", {
    type: "button",
    class: "kin-chip dock-chip",
    "data-kind": k.kind,
    "aria-pressed": state.kinOpen === k.kind ? "true" : "false",
    ...(k.kind === "side" ? {} : { "data-live": "" }),
    onclick: () => {
      state.kinOpen = state.kinOpen === k.kind ? "" : k.kind;
      renderKin(state);
    },
  }, k.mark?.(), el("span", { class: "kin-label" }, k.chip(k.list.length)))));
  const open = kinds.find((k) => k.kind === state.kinOpen);
  let panel = null;
  if (open) {
    const close = el("button", { type: "button", class: "dock-close", "aria-label": "收起", onclick: () => {
      state.kinOpen = "";
      renderKin(state);
    } }, uiIcon("close"));
    const rows = open.list.map((item) => item.kind === "terminal" ? terminalRow(item) : el("a", {
      class: "dock-row",
      href: convHash(state.host, item.id),
      onclick: () => {
        const title = (item.title || "").trim();
        if (title) state.link.titles.set(convKey(state.host, item.id), title);
      },
    }, item.generating ? workMark(state.host === "cursor" && state.source === "molten" ? "cursor-molten" : state.host) : el("span", { class: "kin-mark", "aria-hidden": "true" }), el("span", { class: "kin-label" }, (item.title || "").trim() || (item.kind === "side" ? "侧聊" : "子任务")), uiIcon("chevron")));
    panel = el("section", { class: "dock-panel", "data-kind": open.kind, ...(open.kind === "side" ? {} : { "data-live": "" }) }, el("div", { class: "dock-head" }, el("h2", {}, open.head(open.list.length)), close), el("div", { class: "dock-list" }, ...rows));
    // only an opening comes in; a refresh of an open list, or another chip's list, takes its place still
    if (!state.kinShown) panel.dataset.enter = "";
  }
  const old = box.querySelector(":scope > .dock-panel:not([data-leave])");
  let leaving = null;
  if (!panel && old) {
    leaving = old;
    delete leaving.dataset.enter;
    leaving.dataset.leave = "";
    leaving.inert = true;
    const gone = () => leaving.remove();
    leaving.addEventListener("animationend", gone, { once: true });
    setTimeout(gone, 300);
  }
  state.kinShown = open ? open.kind : "";
  kinDismiss(state, !!open);
  box.replaceChildren(...[panel || leaving, chips].filter(Boolean));
  tickTerminals(state);
}

// refreshRelated reads the side chats and subagents again: one message of the
// first page, for its related. At most one read every 3 seconds per view.
function refreshRelated(state) {
  if (!state.kin || state.relatedTimer) return;
  state.relatedTimer = setTimeout(async () => {
    state.relatedTimer = 0;
    if (current !== state || state.missing || !state.link.ready) return;
    try {
      const page = await hostCall(state.link, state.host, "read", { id: state.id, limit: 1 });
      if (current !== state) return;
      renderKin(state, page.related || null);
      paintFollowups(state, page);
      keepThread(state);
    } catch {
      // the chips stay as they were
    }
  }, 3000);
}

// kinDismiss closes an open chip list on a touch or click outside the chips
// and the list, or on Escape: it floats over the thread, so the thread and the
// composer under it close it first. The touch still does what it does.
function kinDismiss(state, on) {
  if (!on) {
    if (state.kinAway) {
      document.removeEventListener("pointerdown", state.kinAway, true);
      document.removeEventListener("keydown", state.kinAway, true);
      state.kinAway = null;
    }
    return;
  }
  if (state.kinAway) return;
  state.kinAway = (e) => {
    if (current !== state || !state.kin?.isConnected) {
      kinDismiss(state, false);
      return;
    }
    if (e.type === "keydown" ? e.key !== "Escape" : state.kin.contains(e.target)) return;
    state.kinOpen = "";
    renderKin(state);
  };
  document.addEventListener("pointerdown", state.kinAway, true);
  document.addEventListener("keydown", state.kinAway, true);
}

// terminalRow is a terminal the agent left running, as Cursor lists it: its
// description (else its command) and how long it has run.
function terminalRow(t) {
  const words = t.description || t.command;
  return el("div", { class: "dock-row terminal-row", title: t.command }, uiIcon("terminal"), el("span", { class: `kin-label${t.description ? "" : " terminal-command"}` }, words), t.startedAt ? el("time", { class: "dock-time", "data-at": String(t.startedAt) }, elapsed(Date.now() - t.startedAt)) : null);
}

// elapsed is a run time the way Cursor writes it: 44s, 50m 44s, 2h 5m.
function elapsed(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${s % 60}s`;
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
}

// tickTerminals keeps the run times of an open terminal list going, once a
// second, while it is on show and the node is online (offline the list is
// at rest, as every data-live element).
function tickTerminals(state) {
  if (state.termTick || !state.kin?.querySelector("time[data-at]")) return;
  state.termTick = setInterval(() => {
    const times = current === state ? state.kin.querySelectorAll("time[data-at]") : [];
    if (!times.length) {
      clearInterval(state.termTick);
      state.termTick = 0;
      return;
    }
    if (document.hidden || document.documentElement.dataset.conn !== "online") return;
    for (const t of times) t.textContent = elapsed(Date.now() - Number(t.dataset.at));
  }, 1000);
}

// kinItems: the subagents that run now, the terminals the agent left
// running, and the side chats; a subagent that stopped or is old is reached
// from its parent's thread, as in Cursor.
function kinItems(related, terminals) {
  const items = Array.isArray(related?.items) ? related.items : [];
  const seen = new Set();
  const kin = items.filter((it) => it && typeof it.id === "string" && it.id && !seen.has(it.id) && seen.add(it.id) && (it.kind === "side" || (it.kind === "subagent" && it.generating)));
  return [...kin, ...(terminals || []).map((t) => ({ ...t, kind: "terminal" }))];
}

// terminalsOf is what the page takes of the terminals a read or an event
// names: a command each.
function terminalsOf(list) {
  if (!Array.isArray(list)) return [];
  return list.filter((t) => t && typeof t.command === "string" && t.command).slice(0, 16).map((t) => ({
    id: typeof t.id === "string" ? t.id : "",
    description: typeof t.description === "string" ? t.description : "",
    command: t.command,
    startedAt: Number.isFinite(t.started_at) && t.started_at > 0 ? t.started_at : 0,
  }));
}

// paintMainSwitch is the way back from a side chat or a subagent. The chip
// is not a .btn: it stays 28px beside the title.
function paintMainSwitch(state, rel) {
  const header = state.header;
  if (!header) return;
  header.querySelector(":scope > .kin-main")?.remove();
  const parent = rel?.parent;
  if (!parent?.id || (rel.kind !== "side" && rel.kind !== "subagent")) return;
  const chip = el("a", {
    class: "kin-chip kin-main",
    href: convHash(state.host, parent.id),
    "aria-label": "切换主对话",
    onclick: () => {
      const title = (parent.title || "").trim();
      if (title) state.link.titles.set(convKey(state.host, parent.id), title);
    },
  }, el("span", {}, "主对话"));
  if (state.askStop) header.insertBefore(chip, state.askStop);
  else header.append(chip);
}

// paintFollowups takes a first page's word on whether this subagent takes
// follow-ups, as Cursor decides it. While it does not, the composer gives
// way to a line that says so, with the way to the parent; nothing can be
// typed or sent. A page that leaves followups out (an older node, an
// ordinary conversation) takes them.
function paintFollowups(state, page) {
  const locked = page?.related?.kind === "subagent" && page.followups === false;
  state.followupsLocked = locked;
  const note = state.lockedNote;
  const composer = state.composer;
  if (!note || !composer) return;
  if (locked) {
    const parent = state.related?.parent;
    note.replaceChildren(
      el("p", { class: "followups-locked-text" }, "这个子 agent 不接受后续消息"),
      parent?.id ? el("a", {
        class: "btn followups-parent",
        href: convHash(state.host, parent.id),
        onclick: () => {
          const title = (parent.title || "").trim();
          if (title) state.link.titles.set(convKey(state.host, parent.id), title);
        },
      }, "去主对话") : null,
    );
  }
  note.hidden = !locked || !!state.missing;
  composer.hidden = locked || !!state.missing;
  for (const sel of ["#msg", ".send-button", ".cont-button"]) {
    const b = composer.querySelector(sel);
    if (b) b.disabled = locked || !!state.missing;
  }
  if (!locked) state.slot?.();
}

// revealNewest puts the reader on the newest line. The composer and the tabs
// sit outside the scroller, and one assignment to the end stays there: chasing
// a single element's bottom nudged the view on every update.
function revealNewest(thread, smooth = false) {
  const scroller = thread.closest(".conversation-scroll");
  if (!scroller) return;
  const top = Math.max(0, scroller.scrollHeight - scroller.clientHeight);
  if (Math.abs(scroller.scrollTop - top) < 1) return;
  if (smooth && !motionReduced()) scroller.scrollTo({ top, behavior: "smooth" });
  else scroller.scrollTop = top;
}

// showPlace shows the thread where the reader left it (state.place), or at its newest when he was there or the
// place is not among what is painted; messages that came after the last one he had are pointed out.
function showPlace(state) {
  const at = state.place ? nav.goTo(state.thread.closest(".conversation-scroll"), [...state.thread.children], state.place) : null;
  if (!at) revealNewest(state.thread);
  else if (at.newer) showBelow(state);
}

// showBelow points the reader at messages below what he sees: the "新消息" chip comes, once.
function showBelow(state) {
  if (!state.below.hidden) return;
  cancelAnims(state.below);
  state.below.style.opacity = "";
  state.below.style.transform = "";
  state.below.hidden = false;
  riseIn([state.below]);
}

function hideBelow(state) {
  if (!state.below || state.below.hidden) return;
  cancelAnims(state.below);
  if (motionReduced()) {
    state.below.style.opacity = "";
    state.below.style.transform = "";
    state.below.hidden = true;
    return;
  }
  leaveOut(state.below, () => {
    cancelAnims(state.below);
    state.below.style.opacity = "";
    state.below.style.transform = "";
    state.below.hidden = true;
  });
}

// viewHome scrolls the view on show to where it starts: the list (or any other page) to its top, a
// conversation to its newest line. Smoothly; at once with reduced motion.
function viewHome() {
  if (current && route().name === "conversation") revealNewest(current.thread, true);
  else view().scrollTo({ top: 0, behavior: motionReduced() ? "auto" : "smooth" });
}

// showReply paints a Kiro reply the window is still writing, when this read
// does not already contain that text. The history replacing it drops it.
function showReply(state, page) {
  if (state.host !== "kiro" || !state.tail || typeof page?.reply !== "string" || !page.reply) return;
  if ((page.bubbles || []).some((b) => b.role === "assistant" && b.text === page.reply)) return;
  state.tail.reply(page.reply, page.reply_truncated === true);
}

// settleOpen reads the open conversation again in place, the same read as
// entering it, so a turn that ended shows without leaving and coming back.
async function settleOpen(state) {
  if (!state || current !== state || !state.loaded || state.missing) return;
  // A surface replacement already has a full read in flight. Another one
  // would paint over it, or over the failure it has not shown yet.
  if (state.pullShift) {
    state.pullAgain = true;
    return;
  }
  if (state.settling) {
    state.settleAgain = true;
    return;
  }
  state.settling = true;
  try {
    const seq = state.seq;
    const { thread, host } = state;
    const page = await hostCall(state.link, host, "read", { id: state.id, limit: 40 });
    if (current !== state) return;
    const scroller = thread.closest(".conversation-scroll");
    // measured when the read lands, not when it was asked: the reader may have moved
    const atEnd = !scroller || nav.atEnd(scroller);
    const edge = scroller ? scroller.getBoundingClientRect().top : 0;
    const seen = !atEnd && scroller ? [...thread.children].find((e) => e.getBoundingClientRect().bottom > edge + 1) : null;
    const held = seen ? { text: (seen.textContent || "").slice(0, 240), top: seen.getBoundingClientRect().top } : null;
    const bubbles = page.bubbles || [];
    const shifted = sourceShift(state.source, page);
    if (shifted) {
      state.paintedSig = null;
      state.olderStale = true;
    }
    const confirmed = settleEchoes(state, bubbles, true);
    dropAskDrafts(state, bubbles);
    restoreAnswered(state, page);
    fillAsks(state, bubbles);
    const sig = threadSignature(bubbles);
    const repaint = sig !== state.paintedSig;
    if (repaint) {
      state.tail.caughtUp(); // the page read is the history as it stands: steps shown ahead of it are in it, or gone
      thread.replaceChildren(...groupNodes(bubbles, host, confirmed));
      markTurnEnds(thread);
      if (bubbles.length === 0) thread.append(el("p", { class: "empty page-empty" }, "这个对话还没有已保存的消息"));
      restoreEchoes(state);
      restoreAskDrafts(state);
      if (state.echoes.some((e) => e.node.isConnected) || state.askDrafts?.some((d) => d.node?.isConnected)) thread.querySelector(":scope > .empty")?.remove();
      state.paintedSig = sig;
      state.olderTaken = false;
      // The row cursors stay with the source noteMoltenRead has taken.
      if (!shifted) {
        state.nextBefore = page.next_before_rowid || 0;
        state.older.hidden = !state.nextBefore;
        state.olderStale = false;
      }
      if (atEnd) revealNewest(thread);
      else if (held && scroller) {
        const back = [...thread.children].find((e) => (e.textContent || "").slice(0, 240) === held.text);
        if (back) scroller.scrollTop += back.getBoundingClientRect().top - held.top;
      }
    }
    if (!shifted) state.lastRow = Math.max(state.lastRow, page.next_after_rowid || 0);
    paintPartial(thread, page, true);
    paintOfflineNote(thread, page, state.host);
    paintSendPending(thread, page, true);
    syncState(state, page, seq, true);
    const committed = !shifted || !sourceShift(state.source, page);
    if (shifted && committed) {
      state.lastRow = page.next_after_rowid || 0;
      if (repaint || !state.olderTaken) {
        state.nextBefore = page.next_before_rowid || 0;
        state.older.hidden = !state.nextBefore;
        state.olderStale = false;
        // nextBefore is this surface's cursor now. A short first page fills
        // from it; the previous surface's row numbers are no longer here.
        if (typeof state.fillOlder === "function") void state.fillOlder();
      }
    }
    showReply(state, page);
    if (committed) {
      state.syncedAt = Date.now();
      // the turn finished on this open page. Stamp seen and opened together,
      // or the list you go back to counts a badge for a reply you just read.
      if (!state.generating) {
        markSeen(host, state.id, state.syncedAt);
        if (state.link?.node?.id) store.markOpened(localStorage, state.link.node.id, state.id, host, state.syncedAt);
      }
      keptBubbles(state, bubbles, page.next_before_rowid || 0);
      keepThread(state, true);
    }
    restoreStops(state, page);
    paintStops(state);
  } catch (e) {
    // the next event or the later read tries again
  } finally {
    syncQuickReplies(state);
    state.settling = false;
    if (state.settleAgain) {
      state.settleAgain = false;
      settleOpen(state);
    }
  }
}

// pull bubbles saved since the last read (after a turn ends they land in
// Cursor's database within seconds, and after a reconnect the ones missed);
// one pull at a time per view, so two at once do not append the same
// bubbles twice: a pull asked for during one runs after it.
function pullNew(state) {
  if (current !== state || state.missing) return Promise.resolve();
  // A surface replacement holds pullShift until its full read settles.
  // An incremental read that arrives meanwhile only queues: starting another
  // full read while the first is still awaiting would paint the new surface
  // and then toast the first read's failure over it.
  if (state.pullShift || state.pulling) {
    state.pullAgain = true;
    return state.pulling || Promise.resolve();
  }
  state.pulling = (async () => {
    const seq = state.seq;
    let shiftedTo = "";
    try {
      const page = await hostCall(state.link, state.host, "read", { id: state.id, after_rowid: state.lastRow, limit: 100 });
      const thread = $("thread");
      if (!thread || current !== state) return;
      // The row cursor is the previous surface's. Read the new surface whole;
      // appending this page would keep the old rows or skip the new ones.
      // The source and the row cursor stay until that full read paints.
      if (sourceShift(state.source, page)) {
        state.pullShift = true;
        shiftedTo = page.source;
        return;
      }
      syncState(state, page, seq);
      // A read that went out before the first one landed (an event came first) is answered with the
      // latest page, which the first read has shown: only what is past the last row shown is new.
      const fresh = (page.bubbles || []).filter((b) => !(b.rowid <= state.lastRow));
      const confirmed = settleEchoes(state, fresh, true);
      dropAskDrafts(state, fresh);
      restoreAnswered(state, page);
      fillAsks(state, fresh);
      if (fresh.length) {
        const scroller = thread.closest(".conversation-scroll");
        const was = !scroller || nav.atEnd(scroller);
        state.tail.caughtUp(); // the history has the turn's bubbles now: the steps shown ahead of it go
        thread.querySelector(".empty")?.remove();
        clearStops(thread);
        const added = appendBubbles(thread, fresh, confirmed);
        if (was && state.threadReady) riseIn(added);
        // a reader at the newest line stays at it; one who scrolled up is not pulled down, and is shown the way
        if (was) revealNewest(thread);
        else showBelow(state);
      }
      state.lastRow = Math.max(state.lastRow, page.next_after_rowid || 0);
      paintPartial(thread, page);
      paintOfflineNote(thread, page, state.host);
      paintSendPending(thread, page);
      showReply(state, page);
      if (state.kept) {
        // what arrived while the thread is watched reaches the cache too (a moment later), with the time
        state.syncedAt = Date.now();
        if (fresh.length) {
          keptBubbles(state, fresh);
          keepThread(state);
        }
      }
      if (fresh.length) {
        restoreStops(state, page);
        paintStops(state);
      }
    } catch (e) {
      // the next event retries
    } finally {
      const follow = state.pullAgain;
      state.pullAgain = false;
      state.pulling = null;
      if (!shiftedTo) {
        if (follow) pullNew(state);
        return;
      }
      try {
        await loadThread(state);
      } finally {
        state.pullShift = false;
        // The source is still the previous surface: the full read was
        // overtaken before noteMoltenRead took it, or it failed. Read the
        // page again. That is the full read resyncSoon already asked for.
        if (sourceShift(state.source, { source: shiftedTo })) {
          state.pullAgain = false;
          settleOpen(state);
        } else if (follow || state.pullAgain) {
          state.pullAgain = false;
          pullNew(state);
        } else state.pullAgain = false;
      }
    }
  })();
  return state.pulling;
}

function codexSendMode(state) {
  const control = menuSelect({ id: "codex-send-mode", class: "codex-send-mode", "aria-label": "本条发送方式" });
  const follow = el("option", { value: "follow", "data-short-label": "跟随" }, "跟随 Codex");
  control.append(follow, el("option", { value: "queue" }, "排队"), el("option", { value: "steer" }, "插话"));
  const trigger = control.querySelector(".menu-select-trigger");
  const sync = () => {
    control.toggleAttribute("data-override", control.value !== "follow");
    const help = { follow: follow.textContent, queue: "本条等当前回复结束再发", steer: "本条插入当前回复" };
    trigger.title = help[control.value];
    trigger.setAttribute("aria-label", "本条发送方式：" + trigger.title);
  };
  state.modeRevision = 0;
  control.addEventListener("change", () => {
    state.modeRevision++;
    sync();
  });
  state.resetSendMode = () => {
    control.value = "follow";
    sync();
  };
  state.showFollowUp = (value) => {
    if (state.codexFollowUp === value) return;
    state.codexFollowUp = value;
    follow.textContent = value === "queue" ? "跟随 Codex（排队）" : value === "steer" ? "跟随 Codex（插话）" : "跟随 Codex";
    sync();
  };
  state.resetSendMode();
  return control;
}

function refreshCodexQueue() {
  if (document.visibilityState !== "visible" || !current?.showFollowUp || current.legacyQueue || !current.link.ready || current.queueLoading || queueMoves.pending) return;
  loadQueue(current, true);
}

setInterval(refreshCodexQueue, 2500);
document.addEventListener("visibilitychange", refreshCodexQueue);

async function loadQueue(state, poll = false) {
  const gen = state.queueGen || 0;
  const ticket = {};
  state.queueLoading = ticket;
  try {
    const reply = await state.link.call("queue.list", { id: state.id, with_cursor: true, ...(state.showFollowUp && !state.legacyQueue ? { with_codex: true } : {}) });
    if ((state.queueGen || 0) !== gen || state.queueLoading !== ticket || current !== state) return;
    if (state.showFollowUp) {
      state.legacyQueue = !Array.isArray(reply?.codex_items);
      state.showFollowUp(reply?.codex_follow_up);
      const snapshot = JSON.stringify(reply);
      state.queueReadFailed = false;
      if (poll && snapshot === state.queueSnapshot) return;
      state.queueSnapshot = snapshot;
    }
    renderQueue(state, reply);
  } catch (e) {
    if (state.showFollowUp && !state.legacyQueue && (e?.code === "unsupported" || e?.code === "unauthorized")) {
      state.legacyQueue = true;
      return loadQueue(state);
    }
    if (state.showFollowUp && !state.legacyQueue && !conn.notConnected(e) && !state.queueReadFailed) {
      state.queueReadFailed = true;
      console.error("[Codex] queue read failed", e?.code);
      toast(errorText(e), "error", errorRawMuted(e));
    }
    return;
  } finally {
    if (state.queueLoading === ticket) state.queueLoading = null;
  }
}

// hearQueue is a queue the node just said (queue.changed, or the answer to
// cancel / move / 插队): a queue.list that left before this is stale, and an
// older queue.changed (subscribe replay) does not put back what this removed.
function hearQueue(state, reply, count = 0, ts = 0) {
  const at = ts || Date.now();
  if (state.queueAt && at < state.queueAt) return;
  state.queueAt = at;
  state.queueGen = (state.queueGen || 0) + 1;
  state.queueSnapshot = null;
  if (reply?.codex_changed) {
    loadQueue(state);
    return;
  }
  renderQueue(state, reply, count);
}

// queueEvent takes what the node tells of the open conversation's queue, for
// every host: an item went, or one did not. The queue is read again either
// way; a failure is said only when it is news (LIVE_MS). A send that was not
// queued and went unanswered says "uncertain" with no item: its sender hears
// of it from the send itself.
function queueEvent(state, d, live) {
  if (live && d.action === "failed") {
    const label = hostOf(state.host).label;
    if (d.reason === "model_refused") toast(`排队的一条消息没发出：${label} 不接受它选的模型，已从队列里拿掉`, "error");
    else if (d.reason === "followups") toast("排队的一条消息没发出：这个子 agent 不接受后续消息", "error");
    else if (d.reason === "uncertain" && d.item_id) toast(`排队的一条消息可能已经发出：${label} 没有及时回应，不会重发；队列已暂停，点「继续发出」再试`, "error");
  }
  loadQueue(state);
}

let queueHeld = null; // the queue redraw that came while a row was dragged or moves were on their way
const queueMoves = { chain: Promise.resolve(), pending: 0 }; // moves go to the node one by one; the last answer is drawn

// queueParts reads queue.list / queue.changed: an array of tether rows (an
// older node, a reply that did not ask with_cursor, or a host mock) or
// {items, cursor_items}. An array keeps the Cursor-own rows last drawn
// (prev), so a default-array cancel does not wipe 电脑上 before the event.
function queueParts(reply, prev) {
  if (Array.isArray(reply)) return { items: reply, cursor: Array.isArray(prev) ? prev : [], state: null };
  if (!reply || typeof reply !== "object") return { items: [], cursor: [], state: null };
  const face = reply.state && typeof reply.state === "object" ? reply.state : null;
  return {
    items: Array.isArray(reply.items) ? reply.items : [],
    cursor: Array.isArray(reply.cursor_items) ? reply.cursor_items : [],
    state: face,
  };
}

// queueFaceLine is the one line above the rows: why they are not going out,
// and the one action that line can take. Unknown or long words are ignored.
function queueFaceLine(page, face) {
  if (!face || typeof face !== "object") return null;
  const word = (v) => (typeof v === "string" && v.length > 0 && v.length <= 16 ? v : "");
  const heldLines = {
    stopped: "已暂停：上一轮已停止",
    failed: "已暂停：上一轮出错",
    interrupted: "已暂停：上一轮已停止",
    uncertain: "已暂停：上一轮没确认发出",
    surface: "电脑上的 Cursor 暂时连不上",
  };
  const held = word(face.held);
  const waiting = word(face.waiting);
  let text = "";
  let act = "";
  if (held && page.followupsLocked) {
    text = "这个子 agent 不接受后续消息"; // 继续发出 would only be held again
  } else if (held && heldLines[held]) {
    text = heldLines[held];
    act = "resume";
  } else if (waiting === "ask") {
    text = "等待回答";
    act = "ask";
  } else if (waiting === "unreachable") {
    text = "电脑上的 Cursor 暂时连不上";
  } else return null;
  const button = act === "resume"
    ? el("button", {
      class: "btn queue-face-act",
      type: "button",
      onclick: (e) => busy(e.currentTarget, async () => hearQueue(page, await page.link.call("queue.resume", { id: page.id, with_cursor: true }))),
    }, "继续发出")
    : act === "ask"
      ? el("button", {
        class: "btn queue-face-act",
        type: "button",
        onclick: () => {
          const card = document.querySelector("#asks article, #asks .card");
          if (!card) return;
          card.scrollIntoView({ block: "nearest" });
          if (!card.hasAttribute("tabindex")) card.setAttribute("tabindex", "-1");
          card.focus({ preventScroll: true });
        },
      }, "去回答")
      : null;
  return el("p", { class: "queue-face" }, el("span", {}, text), button);
}

// renderQueue shows a conversation's queue. count is given when items are
// only the first of them (the queue the cache kept, shown until the node's
// is read). reply is queue.list, queue.changed, or the cache's shape.
function preserveQueueEdit(state, box) {
  const field = box.querySelector("textarea.queue-edit");
  if (!field || field.value === state.queueEditing.text || !field.value.trim()) return;
  const draft = field.value;
  const preview = el("span", { class: "pending-preview", title: draft }, draft);
  const row = el("div", { class: "live-send-fallback", role: "status", "data-previous": true },
    el("span", {}, "原消息已离开队列，编辑稿已保留", preview),
    el("button", { type: "button", class: "btn small", onclick: async () => {
      if (await writeClipboard(draft)) toast("已复制编辑稿");
      else {
        const copy = el("textarea", { readonly: true, "aria-label": "编辑稿" });
        copy.value = draft;
        preview.replaceChildren(copy);
        copy.select();
      }
    } }, "复制"));
  row.append(iconButton(el("button", { type: "button", class: "btn small", onclick: () => row.remove() }), "close", "丢弃编辑稿"));
  state.text.before(row);
}

function renderQueue(state, reply, count = 0) {
  const box = $("queue");
  if (!box || current !== state) return;
  const host = hostOf(state.host);
  const { id, link } = state;
  const parts = queueParts(reply, host.cursorQueue && state.queue && Array.isArray(state.queue.cursor) ? state.queue.cursor : []);
  const nativeArgs = host.codexQueue ? { with_codex: true } : {};
  if (host.codexQueue && Array.isArray(reply?.codex_items)) {
    state.codexRows = reply.codex_items.map(({ item_id, preview, editable }) => ({ item_id, preview, editable, native: true }));
  }
  const native = state.codexRows || [];
  const items = native.concat(parts.items);
  for (const echo of [...state.echoes]) {
    const key = echo.nativeQueue ? "codex_" + echo.queueId : echo.queueId;
    if (echo.queued && items.some(item => item.item_id === key)) dropEcho(state, echo.node);
  }
  const cursor = host.cursorQueue
    ? parts.cursor.map((it) => ({ item_id: it.id || it.item_id, preview: it.preview, model: it.model }))
    : [];
  if (box.querySelector("ol[data-sorting]") || queueMoves.pending) {
    // a row is being dragged, or the node has yet to answer a move: this redraw waits
    queueHeld = () => renderQueue(state, reply, count);
    return;
  }
  if (state.queueEditing && !items.some(it => it.item_id === state.queueEditing.item)) {
    if (host.codexQueue) preserveQueueEdit(state, box);
    state.queueEditing = null;
    toast("这条排队已经不在了");
  }
  const editor = state.queueEditing;
  const existing = editor && box.querySelector("li.queue-editing");
  if (editor) editor.redraw = () => renderQueue(state, reply, count);
  const focused = box.contains(document.activeElement) ? document.activeElement.closest(".queue-grip")?.closest("li")?.dataset.queueKey : null;
  const previousMotion = queueMotionSnapshot(box);
  const cachedCount = Math.max(count, parts.items.length + cursor.length);
  const total = cachedCount + native.length;
  // the cache keeps the queue as last seen (keepThread); full text stays off the disk
  const clip = (it) => ({ id: it.item_id, preview: it.preview, model: typeof it.model === "string" ? it.model : "" });
  const kept = cachedCount ? { count: cachedCount, items: parts.items.map(clip), ...(cursor.length ? { cursor: cursor.map(clip) } : {}) } : null;
  if (JSON.stringify(kept) !== JSON.stringify(state.queue)) {
    state.queue = kept;
    keepThread(state);
  }
  // the queue is the node's as of now: it carries data-live, and is at rest while the node is away
  box.toggleAttribute("data-live", total > 0);
  if (total === 0) {
    box.hidden = true;
    box.replaceChildren();
    return;
  }
  const canEdit = !editor && !link.denied?.has("unsupported:queue.edit");
  const act = (label, action, args) =>
    iconButton(el("button", { class: "btn small", type: "button", onclick: (e) => busy(e.currentTarget, async () => {
      const result = await link.call(action, { id, with_cursor: true, ...nativeArgs, ...args });
      // Some desktop adapters acknowledge cancellation without a snapshot.
      if (result?.cancelled) await loadQueue(state);
      else hearQueue(state, result);
    }) }), action === "queue.cancel" ? "trash" : "arrow", label);
  const grip = () => el("button", { class: "btn small icon-button queue-grip", type: "button", "aria-label": "排序（按住拖动，或用上下方向键）", title: "按住拖动排序" }, uiIcon("grip"));
  const modelTag = (it) => {
    const model = typeof it.model === "string" && it.model ? modelName(link, state.host, id, it.model) : "";
    return model ? el("span", { class: "queue-model", title: `这条用 ${model}` }, model) : null;
  };
  const stopEdit = () => {
    if (state.queueEditing !== editor || editor.saving) return;
    state.queueEditing = null;
    editor.redraw();
    box.querySelector(`li[data-queue-key="${CSS.escape(editor.item)}"] button[aria-label="编辑"]`)?.focus({ preventScroll: true });
  };
  const local = cursor.length
    ? el(
        "ol",
        { class: "queue-cursor" },
        ...cursor.map((it) => {
          // the computer can hold a row whose text the node could not read
          const said = typeof it.preview === "string" && it.preview.trim() ? it.preview : "";
          const text = el("p", { class: "text", title: said || null, "data-empty": !said }, said || "读不到文字，请在电脑上看");
          return el("li", { "data-queue-key": it.item_id, "data-cursor": "" }, el("span", { class: "queue-local" }, "电脑上"), text, modelTag(it), el("div", { class: "row" }, act("取消", "queue.cancel", { item_id: it.item_id })));
        }),
      )
    : null;
  const list = items.length
    ? el(
        "ol",
        {},
        ...items.map((it) => {
          if (editor && editor.item === it.item_id) {
            if (existing) return null;
            const ta = el("textarea", { class: "queue-edit", rows: "1", "aria-label": "排队正文", "data-needs-node": true });
            ta.value = editor.text;
            ta.addEventListener("input", () => growComposer(ta));
            ta.addEventListener("keydown", (e) => {
              if (e.isComposing || e.keyCode === 229 || editor.saving) return;
              if (e.key === "Escape") {
                e.preventDefault();
                stopEdit();
              } else if (e.key === "Enter" && !e.shiftKey && !e.altKey && (e.ctrlKey || e.metaKey || matchMedia("(pointer:fine)").matches)) {
                e.preventDefault();
                save.click();
              }
            });
            const save = iconButton(
              el("button", {
                class: "btn small",
                type: "button",
                "data-needs-node": true,
                onclick: (e) =>
                  busy(e.currentTarget, async () => {
                    if (state.queueEditing !== editor || editor.saving) return;
                    if (!ta.value.trim()) throw new Error("请填写排队消息");
                    editor.saving = ta.readOnly = cancel.disabled = true;
                    const gen = state.queueGen;
                    try {
                      const result = await tapCall(link, "queue.edit", { id, item_id: it.item_id, text: ta.value, expected_text: editor.text, with_cursor: true, ...nativeArgs });
                      if (current !== state || state.queueEditing !== editor) return;
                      state.queueEditing = null;
                      if (state.queueGen === gen) hearQueue(state, result);
                      else {
                        editor.redraw();
                        loadQueue(state);
                      }
                    } catch (err) {
                      if (current !== state || state.queueEditing !== editor) return;
                      if (nodeRaw(err) === "queue message changed during edit") {
                        throw new Error("另一端已修改这条消息，请复制你的改动后重新打开");
                      }
                      if (err?.code === "unsupported" || /no such queue item/.test(nodeRaw(err))) {
                        if (host.codexQueue) preserveQueueEdit(state, box);
                        state.queueEditing = null;
                        loadQueue(state);
                      }
                      throw err;
                    } finally {
                      editor.saving = ta.readOnly = cancel.disabled = false;
                    }
                  }),
              }),
              "check",
              "保存",
            );
            const cancel = iconButton(el("button", { class: "btn small queue-edit-dismiss", type: "button", onclick: stopEdit }), "close", "取消编辑");
            return el("li", { class: "queue-editing", "data-queue-key": it.item_id }, ta, el("div", { class: "row" }, save, cancel));
          }
          // Molten, while a turn streams, offers stop-and-send and steer. The one
          // matching Cursor's queueManualSendBehavior2 is highlighted.
          const stopFirst = state.source === "molten";
          const moltenLive = stopFirst && !!state.generating;
          const manualSteer = cur()?.cursor?.composer_queue?.manual === "steer";
          const sendQueued = (steer) => (e) =>
            busy(e.currentTarget, async () => {
              let r;
              try {
                const args = { id, item_id: it.item_id, now: true };
                if (steer) args.steer = true;
                r = await link.call("conversation.send", args);
              } finally {
                loadQueue(state);
              }
              if (r?.fallback === "steer") toast("插不进去，已改为停下当前回复再发出");
              else if (r?.queued) toast(r.how === "stop" ? "已停下当前回复，这条接着发出" : "这条已排到最前，电脑上空下来就发出");
              else toast(r?.how === "steer" ? "已插入当前回复" : r?.how === "queue" ? "已发出" : "已发送");
            });
          const steerHint = "在 Cursor 设置里把队列的立即发送改成插话后可用";
          const steerNow = el("button", { class: "btn small queue-steer" + (manualSteer ? " is-default" : ""), type: "button", disabled: !manualSteer, onclick: sendQueued(true) });
          const steerBtn = iconButton(steerNow, "enter", "插话");
          if (!manualSteer) steerBtn.title = steerHint;
          const canStop = deviceGrant("cursor.conversation.interrupt");
          const stopHint = `这台设备没有停止对话的权限：在这台电脑上运行 ${grantCommand(pageDevice(), "cursor.conversation.interrupt")}`;
          const stopNow = el("button", { class: "btn small queue-send" + (manualSteer ? "" : " is-default"), type: "button", disabled: !canStop, onclick: sendQueued(false) });
          const stopBtn = iconButton(stopNow, "up", "停止并发出");
          if (!canStop) stopBtn.title = stopHint;
          const sendNow = !host.queueNow
            ? null
            : moltenLive
              ? [stopBtn, steerBtn]
              : el(
                  "button",
                  {
                    class: "btn small queue-send",
                    type: "button",
                    "aria-label": stopFirst ? "停止并发出" : "发出",
                    title: stopFirst ? "停下当前回复，接着发出这条" : "立即发出",
                    onclick: sendQueued(false),
                  },
                  el("span", {}, stopFirst ? "停止并发出" : "立即发出"),
                  uiIcon("enter"),
                );
          const edit = canEdit && (!it.native || it.editable)
            ? iconButton(
                el("button", {
                  class: "btn small",
                  type: "button",
                  "data-needs-node": true,
                  onclick: (e) =>
                    busy(e.currentTarget, async () => {
                      const gen = state.queueGen;
                      const r = await tapCall(link, "queue.list", { id, full_item: it.item_id, with_cursor: true, ...nativeArgs });
                      if (current !== state || state.queueEditing || queueFolded()) return;
                      if (state.queueGen !== gen) {
                        if (!state.queue?.items.some(entry => entry.id === it.item_id) && !state.codexRows?.some(entry => entry.item_id === it.item_id)) toast("这条排队已经不在了");
                        else toast("队列已更新，请重新编辑");
                        return;
                      }
                      const listed = it.native ? r.codex_items || [] : queueParts(r, host.cursorQueue && state.queue && Array.isArray(state.queue.cursor) ? state.queue.cursor : []).items;
                      const row = listed.find((x) => x.item_id === it.item_id);
                      if (!row || typeof row.text !== "string") {
                        hearQueue(state, r);
                        toast("这条排队已经不在了");
                        return;
                      }
                      state.queueEditing = { item: it.item_id, text: row.text };
                      hearQueue(state, r);
                    }),
                }),
                "edit",
                "编辑",
              )
            : null;
          const preview = el("p", { class: "text", title: it.preview, onclick: edit ? () => edit.click() : null, "data-editable": !!edit }, it.preview);
          const source = host.codexQueue ? el("span", { class: "queue-local" }, it.native ? "Codex" : "Tether") : null;
          const movable = (it.native ? native : parts.items).length > 1;
          return el("li", { "data-queue-key": it.item_id, "data-codex": !!it.native }, source, preview, it.share ? el("span", { class: "queue-share" }, "来自分享") : null, modelTag(it), el("div", { class: "row" }, sendNow, edit, act("取消", "queue.cancel", { item_id: it.item_id }), movable ? grip() : null));
        }),
      )
    : null;
  // the order is the node's: a drop asks it to move the row there, and the node's answer is drawn
  if (list && !existing) {
    reorder.sortable(list, {
      grip: ".queue-grip",
      allowed: () => !conn.held(),
      moved: (row, _from, to) => {
        queueHeld = null; // the node's answer to the move is newer than what waited
        const isNative = row.hasAttribute("data-codex");
        if (isNative !== (to < native.length)) {
          loadQueue(state);
          toast("Codex 和 Tether 队列只能分别排序");
          return;
        }
        const args = { id, item_id: row.dataset.queueKey, position: to + 1 - (isNative ? 0 : native.length), with_cursor: true, ...nativeArgs };
        queueMoves.pending++;
        queueMoves.chain = queueMoves.chain.then(async () => {
          let next, failed;
          try {
            next = await link.call("queue.move", args);
          } catch (e) {
            failed = e;
          }
          queueMoves.pending--;
          if (failed) {
            queueHeld = null;
            loadQueue(state);
            if (conn.notConnected(failed)) toast(conn.NOT_YET);
            else toast(errorText(failed), "error", errorRawMuted(failed));
          } else if (!queueMoves.pending) {
            queueHeld = null;
            hearQueue(state, next);
          }
        });
      },
      settled: () => {
        if (queueMoves.pending) return;
        const held = queueHeld;
        queueHeld = null;
        held?.();
      },
    });
  }
  const fold = (folded) => {
    if (editor) return;
    queueFolded(folded);
    const from = box.getBoundingClientRect().height;
    renderQueue(state, reply, count);
    heightOpen(box, from, box.getBoundingClientRect().height);
    box.querySelector(folded ? ".queue-chip" : ".queue-fold")?.focus({ preventScroll: true });
  };
  box.hidden = false;
  if (!editor && queueFolded()) {
    // folded, the queue is one more of Cursor's chips beside the others: its count, a tap away from the list
    box.dataset.folded = "";
    box.replaceChildren(el("div", { class: "dock-chips" }, el("button", { type: "button", class: "dock-chip queue-chip", "aria-expanded": "false", "aria-label": `${total} 条排队，展开`, onclick: () => fold(false) }, el("span", { class: "kin-label" }, `${total} 条排队`), uiIcon("chevron"))));
    return;
  }
  delete box.dataset.folded;
  // local or list is null when that side of the queue is empty. replaceChildren
  // turns a null argument into the text "null", which showed as a stray row.
  const face = queueFaceLine(state, parts.state);
  const heading = el("h2", {}, el("button", { type: "button", class: "queue-fold", disabled: !!editor, "aria-expanded": "true", "aria-label": `${total} 条排队，收起`, onclick: () => fold(true) }, el("span", {}, `${total} 条排队`), uiIcon("chevron")));
  const top = [heading, face, local].filter(Boolean);
  if (existing) {
    const activeList = existing.parentElement;
    const index = items.findIndex(it => it.item_id === editor.item);
    const rows = [...list.children];
    for (const child of [...box.children]) if (child !== activeList) child.remove();
    activeList.before(...top);
    for (const row of [...activeList.children]) if (row !== existing) row.remove();
    existing.before(...rows.slice(0, index));
    existing.after(...rows.slice(index));
  } else {
    box.replaceChildren(...top, ...(list ? [list] : []));
  }
  if (editor && !existing) {
    const ta = box.querySelector("textarea.queue-edit");
    growComposer(ta);
    ta.focus({ preventScroll: true });
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.scrollIntoView({ block: "nearest" });
  } else if (focused) list?.querySelector(`li[data-queue-key="${CSS.escape(focused)}"] .queue-grip`)?.focus({ preventScroll: true });
  animateQueue(box, previousMotion);
}

// queueFolded reads, or with a value sets, whether the queue shows as a chip
// only. One choice for every conversation on this device.
const QUEUE_FOLDED = "tether.ui.queue-folded";
function queueFolded(set) {
  try {
    if (set === undefined) return localStorage.getItem(QUEUE_FOLDED) === "1";
    if (set) localStorage.setItem(QUEUE_FOLDED, "1");
    else localStorage.removeItem(QUEUE_FOLDED);
  } catch {
    // no storage: the queue stays open
  }
  return !!set;
}

// onEvent takes a node's event: cards are kept per node whichever is shown;
// everything else only matters for the node on screen.
function onEvent(link, f) {
  if (f.event === "conversation.event") {
    onConversationEvent(link, f);
    return;
  }
  if (f.event === "device.paired" && state && f.data && f.data.device !== state.device.id) {
    toast(`${link.node.name || "电脑"}：一台新设备刚用通行密钥配上`);
    return;
  }
  if (f.event === "confirm.changed") {
    // content-free: id and state only; settled ones leave every open page
    if (f.data && f.data.state !== "pending" && link.confirms.delete(f.data.id)) renderAttention();
    if (f.data && f.data.id && f.data.state && f.data.state !== "pending" && link.authWaiters) {
      for (const fn of link.authWaiters.get(f.data.id) || []) fn(f.data.state);
    }
    loadConfirms(link);
    return;
  }
  if (f.event === "notice.changed") {
    // content-free as well: a new one comes with the list read again
    const d = f.data || {};
    if (d.state === "unread") {
      loadNotices(link);
      return;
    }
    if (d.state === "gone") link.notices.delete(d.id);
    else if (d.state === "read" && link.notices.has(d.id)) link.notices.set(d.id, { ...link.notices.get(d.id), state: "read" });
    paintNotices();
    return;
  }
  if (f.event === "update.changed" && f.data && f.data.update) {
    link.cursor = link.cursor || {};
    link.cursor.update = f.data.update;
    if (link === cur() && route().name === "tools") renderDevices();
    return;
  }
  if (f.event === "hosts.changed") {
    takeHosts(link, f.data);
    return;
  }
  if (f.event === "cursor.surface") {
    noteMoltenControl(link, f.data && f.data.molten);
    return;
  }
  if (f.event === "policy.changed") {
    link.policyHeard = (link.policyHeard || 0) + 1;
    takePolicy(link, f.data);
    return;
  }
  if (link !== cur()) return;
  if (f.event === "plugin.changed" || f.event === "plugin.job") {
    pluginPanel?.note(f);
    return;
  }
  if (f.event === "conversations.changed") {
    // Codex and Kiro say which host changed; Cursor's event says nothing
    const changed = (f.data && f.data.host) || "cursor";
    const ids = f.data && Array.isArray(f.data.ids) ? f.data.ids : null;
    if (current && current.link === link && (current.host || "cursor") === changed && (!ids || ids.includes(current.id))) {
      const now = f.data && f.data.now && f.data.now[current.id];
      // now says whether this conversation still runs. Without it the event
      // only says the history moved: clearing the live line and repainting
      // the thread on every such event is what shakes the view.
      if (now && (now.generating === true || now.asking === true)) setGenerating(current, now.generating === true && now.asking !== true);
      else if (now) setGenerating(current, false);
      if (now && now.generating !== true && now.asking !== true) settleOpen(current);
      else pullNew(current);
    }
    // a side chat opened or closed in Cursor changes the side chat, not this conversation
    if (current && current.link === link && current.host === "cursor" && changed === "cursor") refreshRelated(current);
    if (changed === "codex" && f.data?.receipts === true) link.pendingReceipts = Symbol();
    if (listHost === "active" || changed === listHost) scheduleListRefresh();
    else if (changed === "codex" && f.data?.receipts === true) refreshCodexBadge(link);
  } else if (f.event === "queue.changed" && current && current.link === link && f.conversation === current.id) hearQueue(current, f.data || {}, 0, f.ts);
  else if (f.event === "cursor.started" || f.event === "cursor.exited" || f.event === "node.restarted") refreshStatus();
}

function onConversationEvent(link, f) {
  if (link.guest) {
    const d = f.data || {};
    if (d.type === "share") {
      const note = $("share-pending");
      if (note) note.textContent = d.action === "approved" ? "已批准" : d.action === "rejected" ? "未批准" : d.action === "expired" ? "已过期" : note.textContent;
    }
    if (guestSession && guestSession.link === link) {
      guestSession.link.call("share.read", { limit: 40 }).then((page) => applyGuestPage(guestSession.info, page)).catch((e) => {
        if (e && e.code === "unauthorized") endGuest(true);
      });
    }
    return;
  }
  const d = f.data || {};
  if (d.type === "approval") {
    addAttention(link, f.conversation, d, f.ts);
    return;
  }
  if (d.type === "interrupt") {
    if (d.action === "notify") {
      addAttention(link, f.conversation, d, f.ts);
      if (typeof d.restore === "string") restoreComposer(link, f.conversation, d.restore, f.ts);
      if (current && current.link === link && current.id === f.conversation) settleOpen(current);
    } else if (d.action === "answered") {
      forgetAttention(link, d.card_id);
    } else {
      dropAttention(link, d.card_id);
      // history from subscribe is no toast; the same automatic attempt is said at most once
      const fresh = Math.abs(Date.now() - f.ts) < LIVE_MS;
      const toastKey = `${d.card_id || ""}|${d.action}|${d.attempt || 0}`;
      const verb = { resume: "点 Resume", continue: "发送「继续」", accept: "接受", skip: "跳过" }[d.action] || "处理";
      if (d.auto && link === cur() && fresh && !link.toastedInterrupt.has(toastKey)) {
        link.toastedInterrupt.add(toastKey);
        const what = d.reason === "plan" ? "账号恢复后" : `${CLASS_TEXT[d.class] || d.class}：`;
        toast(`${what}已自动${verb}${d.attempt ? `（第 ${d.attempt} 次）` : ""}`);
      }
    }
    return;
  }
  const state = current;
  if (!state || state.link !== link || f.conversation !== state.id) return;
  const fresh = Math.abs(Date.now() - f.ts) < LIVE_MS;
  // a waiting card went to the agent conversation that started this one; its host's handler below moves seq
  if (fresh && d.delegated === true && typeof d.card === "string") noteDelegated(state, d.card);
  if (d.type === "activity") {
    if (!acceptsActivity(state.host, state.activitySource, d.activity)) return;
    // what the conversation does now, from a node that reports it (any host): the live line says it.
    // seq moves so a read that went out before this word does not put the line back to nothing.
    state.seq++;
    tailDo(state, (tail) => tail.heard({ activity: d.activity }, fresh && unheard(state, f, d)));
    // Keep the open conversation's row in sync without another list RPC.
    // Other rows still use their list snapshots, not extra subscriptions.
    if (state.host === "cursor" && link === cur()) {
      state.rowActivity = { ticket: listTicket, activity: d.activity };
      for (const li of document.querySelectorAll("#conv-list li[data-conversation]")) {
        if (li.dataset.conversation !== "cursor\0" + state.id) continue;
        if (li.querySelector("a.conv")?.dataset.host === "cursor-molten") paintRowActivity(li, "cursor", d.activity, "molten");
        break;
      }
    }
    return;
  }
  if (d.type === "queue") {
    queueEvent(state, d, fresh);
    return;
  }
  if (d.type !== "cursor" && HOST_IDS.includes(d.type)) {
    hostEvent(state, d, fresh);
    return;
  }
  if (state.host !== "cursor") return;
  if (d.type === "cursor_molten") {
    const kids = Array.isArray(d.subagents) ? d.subagents.filter((s) => s && s.generating !== false) : [];
    if (Array.isArray(d.subagents)) paintRunningSubs(state, d.subagents);
    // A turn that ends while a subagent still runs is not a stop.
    if (fresh && d.turn_ended === true && d.reason === "interrupted" && kids.length === 0) noteStop(state);
    // A new turn's announcement carries the turn id and no reply. The previous
    // turn's live line is not this turn's text.
    const started = fresh && d.generating === true && typeof d.running_turn_id === "string" && d.running_turn_id && d.running_turn_id !== state.draftTurn;
    if (started) state.draftTurn = d.running_turn_id;
    // The "writing to the computer" line covers only the wait before this turn.
    // A turn id, the first draft, or an assistant segment (an empty reply) ends it.
    if (started || (fresh && typeof d.reply === "string")) noteSendLanded(state);
    // An empty reply is a segment boundary: that text is in the history now.
    if (fresh && typeof d.reply === "string") {
      tailDo(state, (tail) => tail.reply(d.reply, d.reply_truncated === true));
      if (d.reply && d.generating === true) setGenerating(state, true);
    } else if (started) {
      tailDo(state, (tail) => tail.reply("", false));
      setGenerating(state, true);
    }
    if (d.generating === false) {
      state.draftTurn = "";
      // A read already in flight kept the previous seq. It must not put this turn back.
      state.seq++;
      setGenerating(state, false);
      settleOpen(state);
    }
    return;
  }
  if (d.type === "cursor_ask") {
    cursorAskEvent(state, d, fresh);
    return;
  }
  if (d.type === "cursor_terminals") {
    state.terminals = terminalsOf(d.terminals);
    renderKin(state);
    return;
  }
  switch (d.type) {
    case "thought":
    case "response":
    case "tool":
      // after a gap, what the node replays from before it is history: it does not put back the live line that
      // coming back took down (prime); an event of now does
      if (state.gapAt && f.ts < state.gapAt - LIVE_MS) break;
      // Cursor's hooks tell each step once it is done: it joins the steps of the turn under way, and from a
      // node that says no more the live line shows that the agent works on
      tailDo(state, (tail) => tail.hook(d, fresh && unheard(state, f, d)));
      break;
    case "stop":
      tailDo(state, (tail) => tail.hook(d, false));
      setGenerating(state, false);
      settleOpen(state);
      setTimeout(() => { if (current === state) settleOpen(state); }, 1500);
      loadQueue(state);
      break;
  }
}

// restoreComposer puts a draft Cursor returned to its input into the phone's
// box, or into the kept draft when that conversation is not open. A box or
// draft that already holds something else is left as it is. A later draft
// replaces one only when what is there is still the previous restore. Each
// put-back is taken once (store.takeRestore), including after a reload: a
// node replays a conversation's last events at every subscribe. An event
// older than LIVE_MS is history and never writes, whatever the store says.
// Other conversation events (queue failures, a reconnect that may already
// have delivered a send, Codex/Kiro/DSH/Antigravity) do not write into the
// box; they already treat replay as history (LIVE_MS) and only toast or
// read again.
function restoreComposer(link, conversation, text, ts) {
  if (!link || typeof conversation !== "string" || !conversation || typeof text !== "string" || !text.trim()) return;
  const at = Number(ts);
  if (!Number.isFinite(at) || Math.abs(Date.now() - at) >= LIVE_MS) return;
  const node = link.node && link.node.id;
  if (!node) return;
  const open = current && current.link === link && current.host === "cursor" && current.id === conversation;
  if (matchesAcceptedComposerSend(node, conversation, text)) return;
  if (open?.lastAcceptedSend) {
    const sent = open.lastAcceptedSend;
    const trim = text.trim();
    if (sent.text && trim === sent.text && Date.now() - sent.at < 10 * 60 * 1000) return;
  }
  const box = open ? $("msg") : null;
  const held = box ? box.value : store.draftOf(localStorage, node, conversation, "cursor");
  if (held !== "" && !store.restoreMatch(localStorage, node, conversation, held)) return;
  if (!store.takeRestore(localStorage, node, conversation, at, text)) return;
  if (box) {
    box.value = text;
    box.dispatchEvent(new Event("input"));
    return;
  }
  store.putDraft(localStorage, node, conversation, text, "cursor");
}

// An event older than this is history: a node replays a conversation's last
// events when the page subscribes, and a connection that was down hears what
// it missed late. History shows nothing and says nothing (an old failure is
// no toast, a request the node has forgotten is no card); it only makes the
// page read the conversation again, and the read tells how things stand now.
// A phone whose clock is far from the node's (the node takes up to two
// minutes) hears every event as history and learns by reading, a moment later.
const LIVE_MS = 15000;

// unheard says whether an event of the open conversation is news to this
// view, and so may show as a step of the turn under way ahead of the
// history: it came after the page's read of the thread landed (what
// happened before is in that read, or will be in the next), and the view has
// not heard it already (a node replays a conversation's last events at every
// subscribe, so after a reconnect they come again). Both tell by the event's
// own time; the first compares it with this device's clock, as LIVE_MS does.
function unheard(state, f, d) {
  if (!state.loaded || !(f.ts > state.readAt)) return false;
  const key = [d.type, d.generation || "", d.name || "", String(d.text || d.summary || "").length, JSON.stringify(d.activity ?? "")].join("|");
  const heard = state.heard;
  if (f.ts < heard.ts || (f.ts === heard.ts && heard.keys.has(key))) return false;
  if (f.ts > heard.ts) {
    heard.ts = f.ts;
    heard.keys = new Set();
  }
  heard.keys.add(key);
  return true;
}

// hostEvent takes what Codex and Kiro tell about the open conversation: it
// is generating or not; a turn ended (its messages reach the history a
// moment later, so the page reads twice); Kiro asks, or stops asking.
function hostEvent(state, d, live) {
  if (d.type !== state.host) return;
  if (["turn_ended", "turn_failed", "turn_interrupted", "handed_off", "first_turn_failed"].includes(d.action)) state.showManaged?.("");
  if (!live) {
    // Where the host's read tells how things stand (Kiro) it decides, and
    // before the first read that read is on its way. Codex's read does not
    // tell, so what its events last said about generating stands.
    if (typeof d.generating === "boolean" && !hostOf(state.host).readsState) setGenerating(state, d.generating);
    if (state.loaded) resyncSoon(state);
    return;
  }
  state.seq++;
  if (typeof d.generating === "boolean") {
    const was = state.generating;
    setGenerating(state, d.generating);
    if (d.generating) pullNew(state);
    else if (was) {
      pullNew(state); // the end line can already hold the turn's notice
      settleThread(state);
    }
  }
  if (validAsk(d.ask)) {
    state.asks.set(d.ask.tool_call_id, d.ask);
    renderAsks(state);
  }
  if (typeof d.ask_cleared === "string" && state.asks.delete(d.ask_cleared)) renderAsks(state);
  if (live && typeof d.reply === "string") tailDo(state, (tail) => tail.reply(d.reply, d.reply_truncated === true));
  switch (d.action) {
    case "sent":
      setTimeout(() => pullNew(state), 800);
      break;
    case "turn_interrupted":
    case "turn_ended":
    case "turn_failed":
      setGenerating(state, false);
      settleThread(state);
      if (d.action === "turn_failed") toast(`${hostOf(state.host).label} 这一轮没有跑完`, "error");
      break;
    case "first_turn_failed":
      toast("Codex 首轮没有跑完", "error");
      break;
    case "auto_continued":
      toast("网络中断，已自动发送「继续」");
      break;
    case "auto_continue_limit":
      toast("网络中断后的自动「继续」已到上限，请在电脑上看一下", "error");
      break;
  }
}

function settleThread(state) {
  setTimeout(() => pullNew(state), 1500);
  setTimeout(() => pullNew(state), 6000);
}

// resyncSoon reads the conversation once, whatever number of events asked.
// A full read that an event overtook reads a full page again: an incremental
// read would leave a turn and its cards that the full page no longer has.
function resyncSoon(state, full) {
  if (full) {
    settleOpen(state);
    return;
  }
  if (state.resyncTimer) return;
  state.resyncTimer = setTimeout(() => {
    state.resyncTimer = 0;
    pullNew(state);
  }, 300);
}

// paintPartial puts the one incomplete-read line at the top of the thread,
// or takes it off when this read says the page is whole. A full read that
// leaves partial out is a whole page (the key is omitted when it is false).
// An incremental read that does not say leaves the line as it was.
// paintOfflineNote is the line on a thread read from this computer's saved
// record while the host itself is not open (Antigravity, DSH). A read that
// says offline is false takes the line off.
function paintOfflineNote(thread, page, host) {
  if (!thread || !page || !Object.hasOwn(page, "offline")) return;
  thread.querySelector(":scope > .thread-offline")?.remove();
  if (page.offline === true) thread.prepend(el("p", { class: "hint thread-offline" }, `${hostOf(host).label} 没开，显示的是本机存的记录`));
}

function paintPartial(thread, page, full) {
  if (!thread || !page) return;
  if (!Object.hasOwn(page, "partial")) {
    if (full) thread.querySelector(":scope > .thread-partial")?.remove();
    return;
  }
  thread.querySelector(":scope > .thread-partial")?.remove();
  if (page.partial === true) thread.prepend(partialLine());
}

// noteSendLanded takes the "writing to the computer" line down and keeps a
// later read that still says pending from putting it back. The next send's
// window opens when a full read no longer says pending.
function noteSendLanded(state) {
  if (!state) return;
  state.sendLanded = true;
  state.thread?.querySelector(":scope > .thread-send-pending")?.remove();
}

// sendPendingHeld is true once this send's turn has been seen: the live
// draft is on the page, or the read already says a turn is running.
function sendPendingHeld(state, page) {
  if (state?.sendLanded) return true;
  const draft = state?.tail?.steps?.querySelector("[data-draft]");
  if (draft && (draft.textContent || "").trim()) return true;
  if (page?.generating === true) return true;
  return typeof page?.running_turn_id === "string" && page.running_turn_id !== "";
}

function paintSendPending(thread, page, full) {
  if (!thread || !page) return;
  const state = current && current.thread === thread ? current : null;
  if (!Object.hasOwn(page, "pending")) {
    if (full) {
      thread.querySelector(":scope > .thread-send-pending")?.remove();
      if (state) state.sendLanded = false;
    }
    return;
  }
  thread.querySelector(":scope > .thread-send-pending")?.remove();
  if (page.pending !== true) {
    if (state) state.sendLanded = false;
    return;
  }
  if (sendPendingHeld(state, page)) {
    if (state) state.sendLanded = true;
    return;
  }
  thread.append(el("p", { class: "hint thread-send-pending" }, "已发出，正在写入电脑上的会话…"));
}

// Characters the page shows as \u{XXXX} (the same set the node uses): C0 and
// C1 other than tab and newline, bidi controls, zero-width and format
// characters, line and paragraph separators, fillers, interlinear
// annotations and tags. A newline stays, and is what the line count uses.
const MOLTEN_ESCAPE = /[\u0000-\u0008\u000B-\u001F\u007F\u0080-\u009F\u00AD\u061C\u180E\u200B-\u200D\u200E\u200F\u2028\u2029\u202A-\u202E\u2060-\u2064\u2066-\u2069\uFEFF\u115F\u1160\u3164\uFFA0\uFFF9-\uFFFB]|[\u{E0000}-\u{E007F}]/gu;
const MOLTEN_ACTION = { approve: "批准", reject: "拒绝", accept: "接受", decline: "拒绝", cancel: "取消" };
const LOCAL_ONLY_NOTE = "请在电脑上处理";
const CREATE_PLAN_NOTE = "打开电脑上 Cursor 的 Agents 窗口后会自动处理";
const ESCAPED_NOTE = "含不可见字符，已按可见形式显示";

// Objects and arrays are nested arguments the node emits raw. String()
// would show [object Object]. Compact JSON matches the node's encoding.
function moltenShown(value) {
  let raw;
  if (typeof value === "string") raw = value;
  else if (value == null) raw = "";
  else if (typeof value === "object") raw = JSON.stringify(value);
  else raw = String(value);
  let hit = false;
  MOLTEN_ESCAPE.lastIndex = 0;
  const shown = raw.replace(MOLTEN_ESCAPE, (ch) => {
    hit = true;
    return "\\u{" + ch.codePointAt(0).toString(16).toUpperCase().padStart(4, "0") + "}";
  });
  return { raw, shown, hit };
}

function moltenLineCount(raw, given) {
  const counted = raw.includes("\n") ? raw.split("\n").length : 0;
  const n = typeof given === "number" && Number.isFinite(given) && given > 0 ? Math.floor(given) : 0;
  return Math.max(counted, n);
}

function validMolten(card) {
  return !!card && typeof card === "object" && typeof card.card === "string" && card.card !== "";
}

function moltenFields(card) {
  return Array.isArray(card.fields) ? card.fields.filter((f) => f && typeof f === "object") : [];
}

function moltenForm(card) {
  return Array.isArray(card.form) ? card.form.filter((f) => f && typeof f.name === "string" && f.name) : [];
}

function moltenFieldRow(field) {
  const shown = moltenShown(field.value);
  const lines = moltenLineCount(shown.raw, field.lines);
  const showLines = lines > 1 || (typeof field.lines === "number" && field.lines > 0);
  return el("div", {},
    typeof field.label === "string" && field.label ? el("dt", {}, moltenShown(field.label).shown) : null,
    el("dd", { class: field.mono === true ? "mono molten-mono" : "molten-value" }, shown.shown),
    shown.hit || field.escaped === true ? el("p", { class: "molten-escaped" }, ESCAPED_NOTE) : null,
    showLines ? el("p", { class: "molten-lines" }, `共 ${lines} 行`) : null,
  );
}

function moltenFormNode(fields) {
  return el("div", { class: "molten-form" }, ...fields.map((field) => {
    const name = field.name;
    const label = moltenShown(typeof field.label === "string" && field.label ? field.label : name).shown;
    const type = field.type === "number" || field.type === "integer" || field.type === "boolean" ? field.type : "string";
    if (type === "boolean") {
      return switchField(el("input", { type: "checkbox", "data-name": name, "data-type": "boolean" }), label, { class: "molten-check" });
    }
    const options = Array.isArray(field.enum) ? field.enum.filter((v) => v != null && v !== "").map((v) => String(v)) : [];
    const control = options.length
      ? menuSelect({ "data-name": name, "data-type": "string", "aria-label": label })
      : el("input", { type: "text", "data-name": name, "data-type": type, autocomplete: "off", inputmode: type === "integer" ? "numeric" : type === "number" ? "decimal" : "text" });
    if (options.length) control.replaceChildren(...options.map((v) => el("option", { value: v }, moltenShown(v).shown)));
    return el("label", {}, el("span", {}, label), control);
  }));
}

function moltenContent(card, root) {
  const content = {};
  for (const field of moltenForm(card)) {
    const input = [...root.querySelectorAll("[data-name]")].find((node) => node.getAttribute("data-name") === field.name);
    const type = field.type === "number" || field.type === "integer" || field.type === "boolean" ? field.type : "string";
    if (type === "boolean") {
      // required means the key is present. An unchecked box is false, and it still goes.
      content[field.name] = !!(input && input.checked);
      continue;
    }
    const text = input ? String(input.value) : "";
    if (type === "integer") {
      const raw = text.trim();
      if (!raw) {
        if (field.required) return null;
        continue;
      }
      if (!/^-?\d+$/.test(raw)) return null;
      content[field.name] = Number(raw);
      continue;
    }
    if (type === "number") {
      if (!text.trim()) {
        if (field.required) return null;
        continue;
      }
      const n = Number(text);
      if (!Number.isFinite(n)) return null;
      content[field.name] = n;
      continue;
    }
    if (!text.trim()) {
      if (field.required) return null;
      continue;
    }
    content[field.name] = text;
  }
  return content;
}

function moltenSend(state, card, decision, e) {
  let content;
  if (decision === "accept") {
    const root = e.currentTarget.closest(".molten-card");
    content = root ? moltenContent(card, root) : null;
    if (!content) {
      toast("请先填写完整", "error");
      return;
    }
  }
  void busy(e.currentTarget, async () => {
    const args = { id: state.id, card: card.card, decision };
    if (content) args.content = content;
    let r;
    try {
      r = await hostCall(state.link, state.host, "respond", args);
    } catch (err) {
      if (/^changed\b/.test(nodeRaw(err))) {
        pullNew(state); // the node took the new card; the read shows it
        throw new Error("这一项刚变过，看一眼再处理");
      }
      throw hostError(state.host, err);
    }
    state.interactions = (state.interactions || []).filter((c) => c.card !== card.card);
    renderMolten(state);
    toast(r && r.resolved ? "电脑上已处理" : "已提交");
  });
}

function moltenActions(state, card, blocked) {
  const actions = Array.isArray(card.actions) ? card.actions.filter((a) => typeof a === "string" && a) : [];
  if (!actions.length) return null;
  const hint = `这台设备不能回答这张卡片。在电脑上运行 ${grantCommand(pageDevice(), "cursor.interaction.respond")}`;
  return el("div", { class: "row" }, ...actions.map((decision) => el("button", {
    class: decision === "approve" || decision === "accept" ? "btn primary small" : "btn small",
    type: "button",
    disabled: blocked,
    title: blocked ? hint : "",
    onclick: (e) => moltenSend(state, card, decision, e),
  }, MOLTEN_ACTION[decision] || decision)));
}

// foldHead is a waiting card's first line: what the card is, and a button
// that folds the card down to that line and opens it again. A fold lasts
// while the conversation's page is open and the request waits; a card drawn
// again for the same request stays folded.
function foldHead(state, key, card, what) {
  const folded = (state.folded ||= new Set());
  const button = el("button", { class: "card-fold", type: "button" });
  const paint = () => {
    const on = folded.has(key);
    card.toggleAttribute("data-folded", on);
    iconButton(button, on ? "plus" : "minus", on ? "展开" : "收起");
    button.setAttribute("aria-expanded", String(!on));
  };
  button.addEventListener("click", () => {
    if (!folded.delete(key)) folded.add(key);
    paint();
    // the room the question cards share has changed
    document.querySelectorAll("#asks .ask-scroll").forEach(fitAskScroll);
  });
  card.prepend(el("div", { class: "card-head" }, what, button));
  paint();
  return card;
}

// markDelegated puts under a card's first line that its request went to the
// agent conversation that started this one, or takes that line away. The
// card itself is not drawn again, so an answer being typed in it stays.
function markDelegated(state, card, id) {
  const head = card.querySelector(":scope > .card-head");
  if (!head) return;
  const note = card.querySelector(":scope > .card-note");
  const on = state.delegated?.has(id) === true;
  if (on && !note) head.after(el("p", { class: "card-note" }, "已交给发起 agent"));
  else if (!on && note) note.remove();
}

// takeDelegation takes from a read which waiting cards the node handed to
// the agent conversation that started this one (delegation: card id ->
// {delegated}); noteDelegated takes the same of one card from an event.
function takeDelegation(state, page) {
  const was = [...(state.delegated || [])].sort().join("\n");
  const given = page.delegation && typeof page.delegation === "object" ? page.delegation : {};
  state.delegated = new Set(Object.keys(given).filter((id) => given[id] && given[id].delegated === true));
  return [...state.delegated].sort().join("\n") !== was;
}

function noteDelegated(state, card) {
  if ((state.delegated ||= new Set()).has(card)) return;
  state.delegated.add(card);
  renderAsks(state);
  renderMolten(state);
}

// keepFolds forgets the folds of requests that no longer wait.
function keepFolds(state, prefix, open) {
  if (!state.folded) return;
  for (const key of state.folded) if (key.startsWith(prefix) && !open.has(key.slice(prefix.length))) state.folded.delete(key);
}

// what a card without a title is, in the words of the node's notification
const MOLTEN_KIND = { shell: "Shell 命令待批准", write: "写入待批准", read: "读取待批准", delete: "删除待批准", mcp: "MCP 工具待批准", form: "表单待填写", search: "网页搜索待批准", fetch: "网页抓取待批准", image: "生成图片待批准", mode: "切换模式待确认", plan: "计划", auth: "MCP 授权待处理", scm: "代码仓库连接待确认" };

// moltenCard is an approval as a card: its head and its buttons stay in
// place, and what lies between scrolls.
function moltenCard(state, card) {
  if (card.local_only === true) {
    return el("article", { class: "card molten-card", "data-card": card.card, "data-kind": card.kind || "" }, el("p", { class: "body" }, LOCAL_ONLY_NOTE));
  }
  const fields = moltenFields(card);
  const form = card.kind === "create_plan" ? [] : moltenForm(card);
  const note = card.kind === "create_plan" && ![card.title, ...fields.map((f) => f.value)].some((v) => typeof v === "string" && v.includes(CREATE_PLAN_NOTE));
  const blocked = !deviceGrant("cursor.interaction.respond");
  const grantLine = grantCommand(pageDevice(), "cursor.interaction.respond");
  const what = typeof card.title === "string" && card.title ? moltenShown(card.title).shown : MOLTEN_KIND[card.kind] || "等你处理";
  return foldHead(state, "card:" + card.card, el("article", { class: "card molten-card card-pin", "data-card": card.card, "data-kind": card.kind || "" },
    el("div", { class: "card-scroll" },
      card.escalates === true ? el("p", { class: "molten-escalates", role: "status" }, "自主程度提高") : null,
      blocked ? el("p", { class: "hint" }, `这台设备不能回答这张卡片。在电脑上运行 ${grantLine}`) : null,
      fields.length ? el("dl", { class: "molten-fields" }, ...fields.map(moltenFieldRow)) : null,
      form.length ? moltenFormNode(form) : null,
      note ? el("p", { class: "body molten-plan" }, CREATE_PLAN_NOTE) : null,
    ),
    card.kind === "create_plan" ? null : moltenActions(state, card, blocked),
  ), el("p", { class: "kind" }, what));
}

// moltenSig is a short hash of the card. The attribute only decides whether
// a later read is the same card (so a form the person is filling stays).
// The card's text is not stored in the attribute.
function moltenSig(card) {
  const text = (deviceGrant("cursor.interaction.respond") ? "1" : "0") + JSON.stringify(card);
  let a = 5381;
  let b = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    a = ((a * 33) ^ c) >>> 0;
    b = (b + c + (b << 6) + (b << 16)) >>> 0;
  }
  return text.length.toString(16) + a.toString(16) + b.toString(16);
}

function renderMolten(state) {
  const box = state.moltenBox;
  if (!box || current !== state) return;
  const had = new Map([...box.children].map((c) => [c.dataset.card, c]));
  const cards = (state.interactions || []).map((card) => {
    const sig = moltenSig(card);
    const kept = had.get(card.card);
    if (kept && kept.dataset.sig === sig) return kept;
    const node = moltenCard(state, card);
    node.dataset.sig = sig;
    return node;
  });
  for (const node of cards) markDelegated(state, node, node.dataset.card);
  const line = cards.length ? originLine(state, "originMolten") : null;
  const items = line ? [line, ...cards] : cards;
  for (const child of [...box.children]) if (!items.includes(child)) child.remove();
  items.forEach((item, i) => {
    if (box.children[i] !== item) box.insertBefore(item, box.children[i] || null);
  });
  box.hidden = cards.length === 0;
  keepFolds(state, "card:", new Set(cards.map((c) => c.dataset.card)));
}

function noteMoltenRead(state, page, full) {
  if (state.host !== "cursor" || !page) return;
  if (typeof page.source === "string" && page.source) state.source = page.source;
  // A full page that leaves the turn or the cards out means they are gone.
  // An incremental read that leaves them out has not heard, and keeps them.
  if (full || Object.hasOwn(page, "running_turn_id")) state.runningTurn = typeof page.running_turn_id === "string" ? page.running_turn_id : "";
  if (state.thread) {
    if (state.source) state.thread.dataset.source = state.source;
    else delete state.thread.dataset.source;
    if (state.runningTurn) state.thread.dataset.turn = state.runningTurn;
    else delete state.thread.dataset.turn;
  }
  if (full || Array.isArray(page.interactions)) {
    state.interactions = (Array.isArray(page.interactions) ? page.interactions : []).filter(validMolten);
    renderMolten(state);
  }
  if (Array.isArray(page.subagents) || (full && page.source === "molten")) paintRunningSubs(state, page.subagents);
  state.syncPics?.();
  state.slot?.();
  if (state.source === "molten" && state.id && state.link) {
    const named = (state.link.moltenConvs ||= new Set());
    if (!named.has(state.id)) {
      named.add(state.id);
      state.link.models.delete(convKey(state.host, state.id));
      state.picker?.refresh?.();
    }
  }
}

// syncState takes from a read whether the conversation generates and, for
// Kiro and Cursor, what it still asks. An event says the same sooner, but one
// can be missed or can be stale, and a read cannot: the node answers from its
// own state. seq is the number of events heard when the read went out; a read
// that an event overtook is older than the event and is not taken, and
// another read follows, for it may have told what the event did not.
function syncState(state, page, seq, full) {
  if (current !== state) return;
  if (state.seq !== seq) {
    resyncSoon(state, full === true);
    return;
  }
  state.showManaged?.(page.managed_turn);
  if (state.host === "claude") {
    state.runningTurn = page.running_turn_id || "";
    state.slot?.();
  }
  if (typeof page.source === "string" && page.source) state.activitySource = page.source;
  if (typeof page.generating === "boolean") setGenerating(state, page.generating);
  // Codex's read says whether its last turn stopped midway and can be resumed without a new message
  if (typeof page.resumable === "boolean") {
    state.resumable = page.resumable;
    state.slot?.();
  }
  // a node that reports what the conversation does says so in its read too (null: nothing): it shows at once
  if (Object.hasOwn(page, "activity") && acceptsActivity(state.host, state.activitySource, page.activity)) {
    tailDo(state, (tail) => tail.heard({ activity: page.activity }, false));
  }
  const h = hostOf(state.host);
  const from = originLine(state)?.textContent || "";
  state.origin = page.origin && typeof page.origin.host === "string" ? page.origin : null;
  // Cursor's approval cards are drawn from the read's interactions, before this
  const handed = takeDelegation(state, page);
  if (handed || (originLine(state)?.textContent || "") !== from) renderMolten(state);
  if (h.asks && Array.isArray(page.asks)) {
    state.asks = new Map(page.asks.filter(validAsk).map((a) => [a.tool_call_id, a]));
    renderAsks(state);
  } else if (h.questions) {
    // Cursor's read leaves asks out when nothing waits
    state.asks = new Map((Array.isArray(page.asks) ? page.asks : []).filter(validCursorAsk).map((a) => [a.tool_call_id, a]));
    renderAsks(state);
  } else if (handed) {
    renderAsks(state);
  }
  noteMoltenRead(state, page, full === true);
  reconcileAttention(state, page, full === true);
}

// paintRunningSubs is the subagents still running under this conversation,
// the way Cursor keeps them with the turn: a title and the latest line. One
// the node names by id opens its conversation page.
function paintRunningSubs(state, list) {
  const box = state?.subs;
  if (!box) return;
  const rows = (Array.isArray(list) ? list : []).filter((s) => s && s.generating !== false && (s.title || s.status || s.id));
  box.replaceChildren(...rows.map((s) => {
    const words = [
      el("p", { class: "subagent-title" }, s.title || s.id || "子任务"),
      s.status ? el("p", { class: "subagent-status" }, s.status) : null,
    ];
    if (typeof s.id !== "string" || !s.id) return el("article", { class: "subagent-card" }, ...words);
    return el("a", {
      class: "subagent-card",
      href: convHash(state.host, s.id),
      onclick: () => {
        const title = typeof s.title === "string" ? s.title.trim() : "";
        if (title) state.link.titles.set(convKey(state.host, s.id), title);
      },
    }, el("span", { class: "subagent-words" }, ...words), uiIcon("chevron"));
  }));
  box.hidden = rows.length === 0;
}

// reconcileAttention drops a question or approval this conversation no longer
// lists. A later read that lists the id again may show it.
function reconcileAttention(state, page, full) {
  const link = state?.link;
  if (!link) return;
  const asks = state.asks instanceof Map ? state.asks : null;
  const reportedIx = full || Array.isArray(page?.interactions);
  const ix = new Set((state.interactions || []).map((c) => c && c.card).filter(Boolean));
  let changed = false;
  for (const [key, item] of link.attention) {
    if (!item || item.conversation !== state.id) continue;
    const cls = item.data?.class;
    const id = item.data?.card_id || key;
    if (cls === "question" && asks) {
      if (askListed(asks, id)) link.settledAttention.delete(id);
      else {
        link.settledAttention.add(id);
        link.attention.delete(key);
        changed = true;
      }
    } else if (cls === "approval" && reportedIx) {
      if (ix.has(id)) link.settledAttention.delete(id);
      else {
        link.settledAttention.add(id);
        link.attention.delete(key);
        changed = true;
      }
    }
  }
  if (changed) renderAttention();
}

// askListed is true when this read still has the question, whether the card
// id is the call id or the ask: form the attention list uses.
function askListed(asks, id) {
  if (!asks || !id) return false;
  if (asks.has(id)) return true;
  const bare = id.startsWith("ask:") ? id.slice(4) : id;
  return asks.has(bare) || asks.has("ask:" + bare);
}

// --- Kiro's approvals and questions ---------------------------------------
// Kiro stops a turn to ask: approve a tool call, or answer a question. The
// node sends each as an event to the pages watching the conversation, and
// lists what is still open in the conversation's page; what the card shows
// is what the node gave (tool kind, title, command or path, options), as
// text only. The answer is kiro.interaction.respond, granted per device.

function validAsk(a) {
  return !!a && typeof a === "object" && typeof a.tool_call_id === "string" && a.tool_call_id !== "" && (a.kind === "permission" || a.kind === "question" || a.kind === "command" || a.kind === "approval");
}

function renderAsks(state) {
  const box = state.asksBox;
  if (!box || current !== state) return;
  const h = hostOf(state.host);
  const had = new Map([...box.children].map((c) => [c.dataset.ask, c]));
  const cards = [...state.asks.values()].map((a) => {
    const sig = JSON.stringify(a);
    const kept = had.get(a.tool_call_id);
    if (kept && kept.dataset.sig === sig) return kept;
    const card = h.questions ? cursorAskCard(state, a, kept) : askCard(state, a);
    card.dataset.sig = sig;
    return card;
  });
  for (const card of cards) markDelegated(state, card, card.dataset.ask);
  const line = cards.length ? originLine(state) : null;
  const items = line ? [line, ...cards] : cards;
  // cards that stay are not moved: taking one out and putting it back would take the focus, and with it
  // the keyboard, from an answer being typed in it
  for (const child of [...box.children]) if (!items.includes(child)) child.remove();
  items.forEach((card, i) => {
    if (box.children[i] !== card) box.insertBefore(card, box.children[i] || null);
  });
  const arrived = [...state.asks.values()].filter((a) => !had.has(a.tool_call_id));
  const headline = (a) => {
    if (a.oversize === true) return ASK_OVERSIZE;
    return (h.questions ? a.title || a.questions?.[0]?.prompt : a.title) || "";
  };
  if (arrived.length && state.askLive) {
    state.askLive.textContent = arrived.length > 1 ? `${h.label} 有 ${arrived.length} 条新的请求在等你` : `${h.label} 在等你：${headline(arrived[0])}`;
    state.askLiveFor = arrived.map((a) => a.tool_call_id);
  } else if (state.askLive && state.askLiveFor?.every((k) => !state.asks.has(k))) {
    // what it said is answered: a reader that comes back to it must not hear a wait that is over
    state.askLive.textContent = "";
    state.askLiveFor = null;
  }
  box.hidden = cards.length === 0;
  keepFolds(state, "ask:", state.asks);
  if (state.askStop) state.askStop.hidden = cards.length === 0;
  for (const card of cards) if (!had.has(card.dataset.ask)) motionOnce(card, "motion-item");
  box.querySelectorAll(".ask-scroll").forEach(fitAskScroll);
}

// originLine names the agent conversation that started this one, above its
// cards; the title only comes to a device that may read that host. Each box
// of cards keeps its own line (slot).
function originLine(state, slot = "originEl") {
  const o = state.origin;
  const label = o && hostOf(o.host).label;
  if (!label) return null;
  const title = typeof o.title === "string" ? o.title.slice(0, 64) : "";
  const text = title ? `由 ${label} 对话「${title}」发起` : `由 ${label} 对话发起`;
  if (state[slot]?.textContent !== text) state[slot] = el("p", { class: "ask-origin" }, text);
  return state[slot];
}

function askCard(state, ask) {
  const { id, host, link } = state;
  const question = ask.kind === "question";
  const options = Array.isArray(ask.options) ? ask.options : [];
  const answer = (args, done) => (e) =>
    busy(e.currentTarget, async () => {
      let r;
      try {
        r = await hostCall(link, host, "respond", { id, tool_call_id: ask.tool_call_id, ...args });
      } catch (err) {
        pullNew(state); // the node may have dropped the request: then the card goes
        throw hostError(host, err);
      }
      state.asks.delete(ask.tool_call_id);
      renderAsks(state);
      toast(r && r.resolved ? "电脑上已处理" : done);
    });
  const actions = el("div", { class: "row" });
  const label = hostOf(host).label;
  if (ask.oversize === true) {
    // what could not be shown is never approved from here; a refusal the node offers still goes through
    if (!question) for (const o of options) {
      if (typeof o.id === "string" && o.id && typeof o.kind === "string" && o.kind.startsWith("reject")) actions.append(el("button", { class: "btn small", type: "button", onclick: answer({ option_id: o.id }, `已选：${o.name}`) }, o.name));
    }
    return foldHead(state, "ask:" + ask.tool_call_id, el("article", { class: "card approval", "data-ask": ask.tool_call_id },
      el("p", { class: "body ask-oversize" }, question ? ASK_OVERSIZE : "这条内容太大，手机上放不下，请在电脑上处理"),
      ...(actions.children.length ? [actions] : [])),
    el("p", { class: "kind" }, question ? `${label} 在问你` : `${label} 等你批准`));
  }
  const what = el("p", { class: "kind" }, question ? `${label} 在问你` : `${label} 等你批准`, ask.tool ? ` · ${ask.tool}` : "");
  const parts = [el("p", { class: "body" }, ask.title || "")];
  const pinned = []; // what stays in place with the buttons
  if (ask.detail) parts.push(el("p", { class: "body mono ask-detail", tabindex: "0" }, ask.detail));
  // what the node sent may be a part of what was asked (see askShortened): what could not be seen whole is not approved from here
  const cut = askShortened(ask);
  if (cut) parts.push(el("p", { class: "body ask-warn", role: "note" }, question ? "问题太长，这里只显示了一部分，全文在电脑上。" : "命令太长，这里显示的不是全文：请到电脑上看全文再批准，这里只能拒绝。"));
  const groups = question && Array.isArray(ask.questions) && ask.questions.length > 0 ? ask.questions : null;
  if (groups) {
    const codex = host === "codex";
    const typedLabels = codex || host === "claude";
    const fields = groups.map((q, i) => {
      const multi = q && q.isMultiSelect === true;
      const qopts = Array.isArray(q && q.options) ? q.options.filter((o) => o && (typeof o.id === "string" && o.id || typeof o.text === "string" && o.text)) : [];
      const picks = qopts.map((o) => el("input", { type: multi ? "checkbox" : "radio", name: `ag-ask-${ask.tool_call_id}-${i}`, value: o.id || o.text }));
      const other = el("input", { type: "text", class: "ask-other-text", maxlength: String(OTHER_BYTES), autocomplete: "off" });
      if (!multi) other.addEventListener("input", () => { if (other.value.trim()) for (const p of picks) p.checked = false; });
      if (typedLabels && !multi) for (const pick of picks) pick.addEventListener("change", () => { if (pick.checked) other.value = ""; });
      const prompt = typedLabels ? q.prompt : q.question;
      const box = letteredQuestion(typeof prompt === "string" && prompt ? prompt : `问题 ${i + 1}`, multi, picks, qopts.map((o) => (typedLabels ? o.label : o.text) || o.id), other);
      if (codex && !q.other) other.closest(".ask-other")?.remove();
      return { multi, picks, other, box };
    });
    const go = el("button", { class: "btn ask-go", type: "button" }, "提交");
    const skip = codex ? null : el("button", { class: "btn ask-skip", type: "button", onclick: answer({ dismiss: true }, "已忽略") }, "忽略");
    const pager = askPages(fields, 0, go);
    go.addEventListener("click", (e) => {
      const at = Number(pager.pages.dataset.at || 0);
      if (fields.length > 1 && at < fields.length - 1) { pager.show(at + 1); return; }
      const answers = [];
      for (const [i, f] of fields.entries()) {
        const picked = f.picks.filter((p) => p.checked).map((p) => p.value);
        const free = f.other.value.trim();
        if (!picked.length && !free) { pager.show(i); toast(fields.length > 1 ? `第 ${i + 1} 题还没回答` : codex ? "请先回答问题" : "先写回答，或选忽略", "error"); (f.other.isConnected ? f.other : f.picks[0])?.focus(); return; }
        answers.push({ option_ids: picked, text: free });
      }
      answer({ answers }, "已回答")(e);
    });
    return foldHead(state, "ask:" + ask.tool_call_id, el("article", { class: "card approval ask-sheet", "data-ask": ask.tool_call_id },
      ...(cut ? [el("p", { class: "body ask-warn", role: "note" }, "问题太长，这里只显示了一部分，全文在电脑上。")] : []),
      typedLabels ? el("div", { class: "ask-scroll" }, pager.pages) : pager.pages,
      askFoot(pager.pager, skip, go)),
    el("p", { class: "ask-kicker" }, "问题"));
  } else if (question) {
    const field = el("textarea", { class: "ask-answer", rows: "2", maxlength: 65536, placeholder: "回答", "aria-label": "回答" });
    for (const o of options) actions.append(el("button", { class: "btn small", type: "button", onclick: () => { field.value = o.name; field.focus(); } }, o.name));
    pinned.push(field);
    actions.append(
      el("button", { class: "btn primary small", type: "button", onclick: (e) => { if (!field.value.trim()) { toast("先写回答，或选忽略", "error"); field.focus(); return; } answer({ answer: field.value }, "已回答")(e); } }, "回答"),
      el("button", { class: "btn small", type: "button", onclick: answer({ dismiss: true }, "已忽略") }, "忽略"),
    );
  } else {
    for (const o of options) {
      if (typeof o.id !== "string" || !o.id) continue;
      const kind = typeof o.kind === "string" ? o.kind : "";
      // "allow once" is the strong button; a standing "allow always" is a plain one, and not offered at all for what was not seen whole
      actions.append(el("button", { class: kind === "allow_once" ? "btn primary small" : "btn small", type: "button", disabled: cut && !kind.startsWith("reject"), onclick: answer({ option_id: o.id }, `已选：${o.name}`) }, o.name));
    }
  }
  return foldHead(state, "ask:" + ask.tool_call_id, el("article", { class: "card approval card-pin", "data-ask": ask.tool_call_id },
    el("div", { class: "card-scroll" }, ...parts), ...pinned, actions), what);
}

// --- Cursor's questions ----------------------------------------------------
// In Plan mode a Cursor agent may stop to ask (ask_question): a form of
// questions, each with options, one answer or several. The node sends each
// form to the pages watching the conversation and lists those still waiting
// in its read; the answer goes back through hosts.js's questions action:
// every question answered by its options or by its own text ("其他"), or the
// whole form skipped. The window checks the answer again before it acts.

const OTHER_BYTES = 65536; // the node takes no longer "其他" text
const ASK_OVERSIZE = "这个提问太大，手机上放不下，请在电脑上回答";
let askNames = 0; // radio groups of different cards stay apart

function validCursorAsk(a) {
  if (!a || typeof a !== "object" || typeof a.tool_call_id !== "string" || a.tool_call_id === "") return false;
  if (a.oversize === true) return true;
  return Array.isArray(a.questions) && a.questions.length > 0 && a.questions.every((q) => !!q && typeof q.id === "string" && q.id !== "");
}

// cursorAskEvent takes what the node tells of the open conversation's forms:
// one arrives (ask) or is gone (ask_cleared). History only makes the page
// read again (LIVE_MS), and before the first read that read is on its way.
function cursorAskEvent(state, d, live) {
  if (!live) {
    if (state.loaded) resyncSoon(state);
    return;
  }
  state.seq++;
  if (validCursorAsk(d.ask)) {
    state.asks.set(d.ask.tool_call_id, d.ask);
    renderAsks(state);
  }
  if (typeof d.ask_cleared === "string") {
    if (state.asks.delete(d.ask_cleared)) renderAsks(state);
    refreshAskRecord(state, d.ask_cleared);
  }
}

// questionFailure is what to tell about an answer that did not go through.
function questionFailure(err) {
  if (err.code === "unsupported") return "电脑上的 tether 或 Cursor 补丁太旧，答不了这里的问题：升级 tether、在「设置」页重新打补丁后再试，或在电脑上回答";
  if (err.code === "unauthorized") return err.message;
  if (/^changed\b/.test(nodeRaw(err)) || nodeRaw(err) === "invalid answer") return "回答和问题对不上：问题刚变过，看一眼再答";
  if (err.code === "bad_request") return `回答和问题对不上（问题可能刚变过）：${errorText(err)}`;
  return `没答上：${errorText(err)}`;
}

// True means a different client already settled this exact request.
async function cursorQuestionResolved(link, id, ask, args) {
  try {
    const result = await tapCall(link, HOSTS.cursor.questions, { id, tool_call_id: ask.tool_call_id, ...args });
    return !!result?.resolved;
  } catch (err) {
    if (err.code === "unavailable" && /no longer waiting|^gone\b/i.test(nodeRaw(err))) return true;
    throw err;
  }
}

// askKey is the tray's letter for an option, A then B, wrapping after Z.
function askKey(i) {
  return String.fromCharCode(65 + (i % 26));
}

// letteredQuestion is one question as Cursor's tray draws it: a prompt, then
// each option as a letter key and its label, and "其他..." as the last letter.
// The radio or checkbox stays in the row for the keyboard and for what is sent;
// it is not drawn.
function letteredQuestion(prompt, multi, picks, labels, other) {
  const legendId = `ask-q-${++askNames}`;
  const rows = picks.map((input, j) => {
    input.classList.add("visually-hidden");
    return el("label", { class: "ask-option", "data-key": askKey(j) }, input, el("span", { class: "ask-label" }, labels[j]));
  });
  other.placeholder = "其他...";
  other.setAttribute("aria-label", "其他");
  const free = el("label", { class: "ask-other", "data-key": askKey(picks.length) }, other);
  const mark = () => free.toggleAttribute("data-on", !!other.value.trim());
  other.addEventListener("input", mark);
  return el("fieldset", { class: "ask-question" },
    el("legend", { class: "ask-prompt", id: legendId }, prompt),
    el("div", { class: "ask-choices", role: multi ? "group" : "radiogroup", "aria-labelledby": legendId }, ...rows, free));
}

function askFoot(pager, skip, go) {
  return el("div", { class: "ask-foot" }, pager, skip, go);
}

// askPages shows a form's questions one at a time, as Cursor does: the footer
// carries ‹ n / N › only when there is more than one, a sideways swipe or the
// arrow keys turn the page, and a single answer picked moves on. Every
// question stays in the form (hidden ones too), so what was chosen is kept
// and sent. Its own swipe is why it carries data-swipe-own (gesture.js leaves
// it alone). go, the footer's primary, reads 下一题 until the last question.
const ASK_SWIPE = 48; // px sideways that turn the page
function askPages(fields, from = 0, go) {
  const boxes = fields.map((f) => f.box);
  const pages = el("div", { class: "ask-pages", "data-swipe-own": "" }, ...boxes);
  if (boxes.length < 2) return { pages, pager: null, show() {} };
  let at = Math.max(0, Math.min(boxes.length - 1, from | 0));
  const count = el("span", { class: "ask-count", "aria-live": "polite" });
  const prev = iconButton(el("button", { class: "ask-turn ask-prev", type: "button" }), "chevron", "上一题");
  const next = iconButton(el("button", { class: "ask-turn ask-next", type: "button" }), "chevron", "下一题");
  const paint = () => {
    boxes.forEach((b, i) => { b.hidden = i !== at; });
    pages.dataset.at = String(at);
    count.textContent = `${at + 1} / ${boxes.length}`;
    prev.disabled = at === 0;
    next.disabled = at === boxes.length - 1;
    if (go) go.textContent = at === boxes.length - 1 ? "提交" : "下一题";
    const sc = pages.closest(".ask-scroll");
    if (sc) fitAskScroll(sc);
  };
  let ahead = 0; // the move on after a pick, cancelled by any other turn
  const show = (i) => {
    clearTimeout(ahead);
    const to = Math.max(0, Math.min(boxes.length - 1, i));
    if (to === at) return paint();
    pages.dataset.turn = to > at ? "next" : "prev";
    at = to;
    paint();
    motionOnce(boxes[at], "motion-item");
  };
  prev.addEventListener("click", () => show(at - 1));
  next.addEventListener("click", () => show(at + 1));
  pages.addEventListener("input", paint);
  fields.forEach((f, i) => {
    if (f.multi) return;
    // only a whole answer moves on: a pick beside text in 其他 is two answers, and the page says so on 提交
    for (const p of f.picks) p.addEventListener("change", () => {
      if (!p.checked || i !== at || i === boxes.length - 1 || f.other.value.trim()) return;
      clearTimeout(ahead);
      ahead = setTimeout(() => { if (at === i) show(i + 1); }, 180);
    });
  });
  pages.addEventListener("keydown", (e) => {
    if (e.target.matches("input, textarea")) return;
    if (e.key === "ArrowRight") { e.preventDefault(); show(at + 1); }
    else if (e.key === "ArrowLeft") { e.preventDefault(); show(at - 1); }
  });
  let x0 = null, y0 = 0;
  pages.addEventListener("touchstart", (e) => {
    x0 = e.touches.length === 1 && !e.target.closest("input[type=text], textarea") ? e.touches[0].clientX : null;
    y0 = e.touches[0]?.clientY || 0;
  }, { passive: true });
  pages.addEventListener("touchend", (e) => {
    if (x0 == null) return;
    const t = e.changedTouches[0];
    const dx = t.clientX - x0, dy = t.clientY - y0;
    x0 = null;
    if (Math.abs(dx) < ASK_SWIPE || Math.abs(dx) < Math.abs(dy) * 1.5) return;
    show(dx < 0 ? at + 1 : at - 1);
  }, { passive: true });
  paint();
  return { pages, pager: el("div", { class: "ask-pager" }, prev, count, next), show };
}

// cursorAskCard is a form as a card: a radio button per option where one
// answer is taken, a checkbox where several are, and a text field "其他" for
// each question. was, a card of the same form that is being replaced, gives
// what was already chosen and typed.
function cursorAskCard(state, ask, was) {
  const { id, link } = state;
  bindAskFit();
  if (ask.oversize === true) {
    const skip = el("button", { class: "btn ask-skip", type: "button" }, "跳过");
    const settle = () => {
      state.asks.delete(ask.tool_call_id);
      renderAsks(state);
      forgetAttention(link, ask.tool_call_id);
      forgetAttention(link, "ask:" + ask.tool_call_id);
    };
    skip.addEventListener("click", () => busy(skip, async () => {
      try {
        const r = await tapCall(link, hostOf(state.host).questions, { id, tool_call_id: ask.tool_call_id, skip: true });
        if (r && r.resolved) {
          settle();
          toast("这个问题已经不在等了：可能已在电脑上回答或跳过");
          return;
        }
      } catch (err) {
        if (err.code === "unavailable" && /no longer waiting|^gone\b/i.test(nodeRaw(err))) {
          settle();
          toast("这个问题已经不在等了：可能已在电脑上回答或跳过");
          return;
        }
        pullNew(state);
        throw new Error(questionFailure(err));
      }
      settle();
      toast("已跳过");
    }));
    return foldHead(state, "ask:" + ask.tool_call_id, el("article", { class: "card approval cursor-ask ask-sheet", "data-ask": ask.tool_call_id },
      el("p", { class: "body ask-oversize" }, ASK_OVERSIZE),
      askFoot(null, skip, null)),
    el("p", { class: "ask-kicker" }, "问题"));
  }
  const settle = () => {
    state.asks.delete(ask.tool_call_id);
    renderAsks(state);
    forgetAttention(link, ask.tool_call_id);
    forgetAttention(link, "ask:" + ask.tool_call_id);
  };
  const respond = (button, args, done) => {
    const other = button === go ? skip : go;
    other.disabled = true;
    return busy(button, async () => {
      try {
        if (await cursorQuestionResolved(link, id, ask, args)) {
          settle();
          toast("这个问题已经不在等了：可能已在电脑上回答或跳过");
          return;
        }
      } catch (err) {
        pullNew(state); // the node may have dropped the form: then the card goes
        throw new Error(questionFailure(err));
      }
      settle();
      placeAskDraft(state, ask, args);
      toast(done);
    }).finally(() => { other.disabled = false; });
  };
  const { pages, foot, skip, go } = cursorQuestionForm(ask, was, respond);
  const scroll = el("div", { class: "ask-scroll" }, pages);
  return foldHead(state, "ask:" + ask.tool_call_id, el("article", { class: "card approval cursor-ask ask-sheet", "data-ask": ask.tool_call_id },
    scroll, foot), el("p", { class: "ask-kicker" }, "问题"));
}

// Both the conversation and the approvals inbox use the same field IDs, option
// values, validation and pager. Only the surrounding layout and settlement differ.
function cursorQuestionForm(ask, was, respond) {
  const fields = ask.questions.map((q, i) => {
    const multi = q.allow_multiple === true;
    const name = `ask-${++askNames}`;
    const options = (Array.isArray(q.options) ? q.options : []).filter((o) => o && typeof o.id === "string" && o.id);
    const picks = options.map((o) => el("input", { type: multi ? "checkbox" : "radio", name, value: o.id, "data-q": q.id }));
    const other = el("input", { type: "text", class: "ask-other-text", maxlength: OTHER_BYTES, autocomplete: "off", "data-q": q.id });
    // with one answer taken, text in "其他" is that answer
    if (!multi) other.addEventListener("input", () => { if (other.value.trim()) for (const p of picks) p.checked = false; });
    const box = letteredQuestion(typeof q.prompt === "string" && q.prompt ? q.prompt : `问题 ${i + 1}`, multi, picks, options.map((o) => typeof o.label === "string" && o.label ? o.label : o.id), other);
    box.addEventListener("input", () => delete box.dataset.invalid);
    return { q, multi, picks, other, box };
  });
  if (was) {
    const before = new Map([...was.querySelectorAll("input")].map((x) => [`${x.dataset.q}\u0000${x.type === "text" ? "" : x.value}`, x]));
    for (const x of fields.flatMap((f) => [...f.picks, f.other])) {
      const b = before.get(`${x.dataset.q}\u0000${x.type === "text" ? "" : x.value}`);
      if (b && x.type === "text") x.value = b.value;
      else if (b) x.checked = b.checked;
    }
    for (const f of fields) f.other.closest(".ask-other")?.toggleAttribute("data-on", !!f.other.value.trim());
  }
  const go = el("button", { class: "btn ask-go", type: "button" }, "提交");
  const pager = askPages(fields, Number(was?.querySelector(".ask-pages")?.dataset.at || 0), go);
  // answer is what the form says, as answers and other, or null when a question has no answer or two where one is taken
  const answer = () => {
    const answers = {}, other = {};
    for (const f of fields) delete f.box.dataset.invalid;
    for (const [i, f] of fields.entries()) {
      const which = fields.length > 1 ? `第 ${i + 1} 题` : "这个问题";
      const picked = f.picks.filter((p) => p.checked).map((p) => p.value);
      const free = f.other.value.trim();
      const wrong = !picked.length && !free ? `${which}还没回答：${f.multi ? "选至少一项" : "选一项"}，或在「其他」里写`
        : !f.multi && picked.length && free ? `${which}只能有一个答案：选项和「其他」只留一个`
        : enc.encode(free).length > OTHER_BYTES ? `${which}的「其他」太长了：最多 ${OTHER_BYTES} 字节` : "";
      if (wrong) {
        f.box.dataset.invalid = "true";
        toast(wrong, "error");
        pager.show(i);
        (f.picks.find((p) => p.checked) || f.picks[0] || f.other).focus({ preventScroll: true });
        f.box.scrollIntoView({ block: "nearest" });
        return null;
      }
      if (picked.length) answers[f.q.id] = picked;
      if (free) other[f.q.id] = free;
    }
    return { ...(Object.keys(answers).length ? { answers } : {}), ...(Object.keys(other).length ? { other } : {}) };
  };
  const skip = el("button", { class: "btn ask-skip", type: "button" }, "跳过");
  go.addEventListener("click", () => {
    const at = Number(pager.pages.dataset.at || 0);
    if (fields.length > 1 && at < fields.length - 1) { pager.show(at + 1); return; }
    const a = answer();
    if (a) respond(go, a, "已回答");
  });
  skip.addEventListener("click", () => respond(skip, { skip: true }, "已跳过"));
  return { pages: pager.pages, foot: askFoot(pager.pager, skip, go), skip, go };
}

// askCap is how tall the scrolling part of a question card may be: a share of
// the visual viewport, and never so tall that the header or the composer
// leaves the screen. Several cards share that room.
function askCap(from) {
  const vv = window.visualViewport;
  const vh = (vv && vv.height) || window.innerHeight;
  // The stack keeps an earlier view in the document. Measuring that one
  // (its client height is 0 while it is off-screen) would pin every card
  // to the floor.
  const view = (from && from.closest("main")) || document.querySelector("main#view");
  if (!view || view.clientHeight < 1) return Math.max(72, Math.floor(vh * 0.5));
  const cs = getComputedStyle(view);
  let used = (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.paddingBottom) || 0);
  const scrolls = [...view.querySelectorAll(".ask-scroll")].filter((s) => !s.closest("[data-folded]")); // a folded card takes no share
  for (const child of view.children) {
    if (child.hidden) continue;
    if (child.id === "asks") {
      const as = getComputedStyle(child);
      used += (parseFloat(as.marginTop) || 0) + (parseFloat(as.marginBottom) || 0);
      for (const card of child.querySelectorAll(".ask-sheet")) {
        const ps = getComputedStyle(card);
        used += (parseFloat(ps.paddingTop) || 0) + (parseFloat(ps.paddingBottom) || 0);
        used += (parseFloat(ps.borderTopWidth) || 0) + (parseFloat(ps.borderBottomWidth) || 0);
        used += (parseFloat(ps.marginTop) || 0) + (parseFloat(ps.marginBottom) || 0);
        for (const part of card.children) {
          if (part.classList.contains("ask-scroll")) continue;
          used += part.getBoundingClientRect().height;
          const s = getComputedStyle(part);
          used += (parseFloat(s.marginTop) || 0) + (parseFloat(s.marginBottom) || 0);
        }
      }
      continue;
    }
    if (child.classList.contains("conversation-scroll")) {
      used += parseFloat(getComputedStyle(child).minHeight) || 0;
      continue;
    }
    used += child.getBoundingClientRect().height;
    const s = getComputedStyle(child);
    used += (parseFloat(s.marginTop) || 0) + (parseFloat(s.marginBottom) || 0);
  }
  const n = Math.max(1, scrolls.length);
  const room = (view.clientHeight - used - 4) / n;
  const share = (vh * 0.5) / n;
  return Math.max(72, Math.floor(Math.min(room, share)));
}

// fitAskScroll sizes the question scroller. When the question is taller than
// the cap, the bottom edge cuts through the middle of an option row. A prompt
// that is itself taller than the cap just uses the cap.
function fitAskScroll(scroll) {
  if (!scroll || !scroll.isConnected) return;
  scroll.style.maxHeight = "";
  const cap = askCap(scroll);
  if (scroll.scrollHeight <= cap + 1) return;
  const page = scroll.querySelector(".ask-question:not([hidden])") || scroll;
  const prompt = page.querySelector(".ask-prompt");
  if (prompt && prompt.offsetHeight >= cap) {
    scroll.style.maxHeight = cap + "px";
    return;
  }
  const rows = [...page.querySelectorAll(".ask-option, .ask-other")];
  const origin = scroll.getBoundingClientRect().top;
  const relTop = (el) => el.getBoundingClientRect().top - origin + scroll.scrollTop;
  let idx = -1;
  for (let i = 0; i < rows.length; i++) {
    if (relTop(rows[i]) < cap) idx = i;
    else break;
  }
  if (idx < 0) {
    scroll.style.maxHeight = cap + "px";
    return;
  }
  const cutAt = (i) => relTop(rows[i]) + rows[i].offsetHeight / 2;
  let maxH = cutAt(idx);
  if (maxH > cap) {
    const top = relTop(rows[idx]);
    const h = rows[idx].offsetHeight || 1;
    const frac = (cap - top) / h;
    if (frac >= 0.3 && frac <= 0.7) maxH = cap;
    else if (idx > 0) maxH = Math.min(cap, cutAt(idx - 1));
    else maxH = cap;
  }
  scroll.style.maxHeight = Math.max(72, Math.round(maxH)) + "px";
  // max-height and the border edge can disagree by a pixel or two. Move the
  // edge onto the middle of whichever row it actually cuts.
  const edge = scroll.getBoundingClientRect().bottom;
  for (const row of rows) {
    const r = row.getBoundingClientRect();
    if (r.height < 1 || r.top >= edge - 0.5 || r.bottom <= edge + 0.5) continue;
    const next = scroll.getBoundingClientRect().height + (r.top + r.height / 2 - edge);
    if (next >= 72 && next <= cap + 0.5) scroll.style.maxHeight = Math.round(next) + "px";
    break;
  }
}

function bindAskFit() {
  if (bindAskFit.done) return;
  bindAskFit.done = true;
  const run = () => document.querySelectorAll("#asks .ask-scroll").forEach(fitAskScroll);
  addEventListener("resize", run);
  if (window.visualViewport) window.visualViewport.addEventListener("resize", run);
  document.addEventListener("focusin", (e) => {
    if (e.target?.classList?.contains("ask-other-text")) requestAnimationFrame(run);
  });
  document.addEventListener("focusout", (e) => {
    if (e.target?.classList?.contains("ask-other-text")) requestAnimationFrame(run);
  });
  document.fonts?.ready?.then(run);
}

// --- new conversation ------------------------------------------------------

function renderNew() { return uiRenderNew(); }

// Launch host choice is shared by new/open forms for each paired computer.
const launchHosts = new WeakMap();
function launchHostControl(link, id, onChange) {
  const select = menuSelect({ id });
  for (const h of HOST_IDS) select.append(el("option", { value: h }, hostOf(h).label));
  select.value = launchHosts.get(link) || "cursor";
  select.addEventListener("change", () => { launchHosts.set(link, select.value); onChange(select.value); });
  select.hidden = true;
  select.tabIndex = -1;
  select.setAttribute("aria-hidden", "true");
  const choices = HOST_IDS.map((h) => {
    const radio = el("input", { type: "radio", name: id + "-choice", value: h, checked: select.value === h });
    radio.addEventListener("change", () => {
      if (!radio.checked) return;
      select.value = h;
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    return el("label", { class: "host-segment" }, radio, el("span", {}, hostOf(h).label));
  });
  select.addEventListener("change", () => choices.forEach((label) => {
    const radio = label.querySelector("input");
    radio.checked = radio.value === select.value;
  }));
  const fs = el("fieldset", { class: "launch-host" }, el("legend", { class: "visually-hidden" }, "宿主"), select, ...choices);
  fs.addEventListener("scroll", () => updateHostScrollFade(fs), { passive: true });
  if (typeof ResizeObserver === "function") {
    const sized = new ResizeObserver(() => {
      if (fs.isConnected) updateHostScrollFade(fs);
      else sized.disconnect();
    });
    sized.observe(fs);
  }
  return fs;
}
// A refused codex.* or kiro.* call counts toward the session's refusals (a
// node closes a session after three), so the launch pages go through the
// guard the lists use (hosts.js): what the page asks for by itself (the
// workspace list) is not sent again once refused, what a person taps (a new
// conversation, opening a folder) is sent every time; and a refusal says
// what to run on the computer.
async function callLaunch(link, action, args) {
  const host = HOST_IDS.find((id) => id !== "cursor" && action.startsWith(id + "."));
  if (!host) return link.call(action, args);
  return callGuarded(link, action, args, state.device.id, { manual: !action.endsWith(".conversations.list") });
}
// --- remote commands -------------------------------------------------------

// pluginPanel is the tools page's 插件 section. Leaving that page stops it,
// so a job it was waiting on is not asked about any more.
let pluginPanel = null;
function closePlugins() {
  if (!pluginPanel) return;
  pluginPanel.stop();
  pluginPanel = null;
}

// renderDevices paints the settings page's 设备 tab, when it is on show.
function renderDevices() {
  const box = $("settings-devices");
  if (!box) return;
  paintDevices(box, {
    links,
    device: state.device,
    askConfirm,
    forgetNode,
    toast,
    errorText,
    errorRaw: errorRawMuted,
    knownStatus,
    reset: forgetButton("重置本机", "btn small danger"),
  });
}

// The settings page shows one group at a time; #/tools/<id> opens a group,
// and the page comes back to the one last shown.
const SETTINGS_TABS = [
  ["device", "本机"],
  ["runtime", "电脑"],
  ["devices", "设备"],
  ["accounts", "账号"],
  ["plugins", "插件"],
  ["maintenance", "维护"],
];
let settingsTab = "device";

function toolsGroup(id, ...sections) {
  const items = sections.filter(Boolean);
  return el(
    "div",
    { class: "tools-group", id: "tools-group-" + id, role: "tabpanel", "aria-labelledby": "settings-tab-" + id, hidden: id !== settingsTab },
    ...items,
  );
}

function settingsTabs() {
  const bar = el("div", { class: "status-tabs settings-tabs", role: "tablist", "aria-label": "设置" });
  const pick = (id, focus) => {
    const previous = bar.querySelector('[aria-selected="true"]');
    settingsTab = id;
    if (id === "device") paintPushGaps();
    for (const tab of bar.querySelectorAll(".status-tab")) {
      const on = tab.dataset.tab === id;
      tab.setAttribute("aria-selected", String(on));
      tab.tabIndex = on ? 0 : -1;
      if (on && focus) tab.focus();
    }
    glideSelection(previous, bar.querySelector('[aria-selected="true"]'));
    for (const [tid] of SETTINGS_TABS) {
      const panel = $("tools-group-" + tid);
      if (!panel) continue;
      const was = panel.hidden;
      panel.hidden = tid !== id;
      if (was && !panel.hidden) motionOnce(panel);
    }
    history.replaceState(history.state, "", location.pathname + location.search + "#/tools/" + id);
  };
  for (const [id, label] of SETTINGS_TABS) {
    const on = id === settingsTab;
    bar.append(el("button", {
      type: "button", class: "status-tab", role: "tab", id: "settings-tab-" + id, "data-tab": id,
      "aria-selected": String(on), "aria-controls": "tools-group-" + id, tabindex: on ? "0" : "-1",
      onclick: () => pick(id, false),
    }, label));
  }
  bar.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    const ids = SETTINGS_TABS.map(([id]) => id);
    const step = e.key === "ArrowRight" ? 1 : -1;
    pick(ids[(ids.indexOf(settingsTab) + step + ids.length) % ids.length], true);
    e.preventDefault();
  });
  return bar;
}

// selfDeviceSection is this device's own note, short number and id.
// device.rename changes only the caller; the note is text, never an id.
function selfDeviceSection(link) {
  const dev = state && state.device;
  if (!dev || !dev.id) return null;
  const label = el("span", { id: "self-device-label", title: dev.name || "设备" }, dev.name || "设备");
  const err = el("p", { class: "form-error", role: "alert" });
  const input = el("input", { id: "self-note", class: "compact-input", "aria-label": "设备名称", value: dev.name || "", maxlength: "64", autocomplete: "off", autocapitalize: "off", spellcheck: "false", enterkeyhint: "done" });
  const paint = (row) => {
    label.textContent = deviceLabel(row || { name: state.device.name });
    label.title = label.textContent;
  };
  if (knownDevice(dev.id)) paint(knownDevice(dev.id));
  if (link && link.ready) {
    link.call("device.list", {}).then((rows) => {
      if (!label.isConnected) return;
      rememberDevices(rows);
      const row = Array.isArray(rows) ? rows.find((d) => d && (d.self || d.id === dev.id)) : null;
      if (row) paint(row);
    }).catch((ex) => {
      if (!err.isConnected || err.textContent) return;
      if (ex && ex.code === "unauthorized") err.textContent = grantCommand(dev.id, "device.list");
    });
  }
  const copy = el("button", { class: "btn icon-button setting-control", type: "button", "aria-label": "复制编号", title: "复制编号", onclick: (e) => busy(e.currentTarget, async () => {
    if (!(await writeClipboard(dev.id))) throw new Error("复制失败");
    toast("已复制编号");
  }) }, uiIcon("copy"));
  const submit = el("button", { class: "btn icon-button setting-control", type: "submit", hidden: true, "aria-label": "保存名称", title: "保存名称" }, uiIcon("check"));
  const edit = el("button", { id: "self-name-edit", class: "btn icon-button setting-control", type: "button", "aria-label": "修改设备名称", title: "修改名称", "aria-controls": "self-note" }, uiIcon("pencil"));
  const display = el("div", { class: "self-name-display" }, label, edit);
  const dirty = () => (noteText(input.value) || "手机") !== (dev.name || "手机");
  input.addEventListener("input", () => { submit.hidden = !dirty(); });
  const form = el("form", { class: "self-note-form", hidden: true }, input, submit);
  const closeEditor = (focus) => {
    input.value = dev.name || "";
    submit.hidden = true;
    form.hidden = true;
    display.hidden = false;
    if (focus) edit.focus();
  };
  edit.addEventListener("click", () => {
    display.hidden = true;
    form.hidden = false;
    err.textContent = "";
    input.focus();
    input.select();
  });
  form.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || submit.disabled) return;
    event.preventDefault();
    event.stopPropagation();
    err.textContent = "";
    closeEditor(true);
  });
  form.addEventListener("focusout", (event) => {
    if (!form.contains(event.relatedTarget) && !dirty() && !submit.disabled) closeEditor(false);
  });
  form.addEventListener("submit", (e) => {
    e.preventDefault();
    if (submit.disabled) return;
    if (!dirty()) return closeEditor(true);
    if (!link || link !== cur()) return;
    busy(submit, async () => {
      err.textContent = "";
      const draft = input.value;
      const name = noteText(draft) || "手机";
      try {
        const r = await link.call("device.rename", { name });
        if (state?.device?.id !== dev.id) return;
        dev.name = state.device.name = r?.name || name;
        save();
        if (input.value === draft) input.value = dev.name;
        submit.hidden = !dirty();
        const row = knownDevice(dev.id) || { id: dev.id, name: state.device.name };
        row.name = state.device.name;
        if (r && r.short) row.short = r.short;
        if (!knownDevice(dev.id)) rememberDevices([row]);
        paint(knownDevice(dev.id) || row);
        if (!dirty()) closeEditor(form.contains(document.activeElement));
        toast("已保存名称");
      } catch (ex) {
        err.textContent = ex && ex.code === "unauthorized" ? grantCommand(dev.id, "device.rename") : ((ex && ex.message) || "没保存");
        throw ex;
      }
    });
  });
  return el("section", { id: "self-device" },
    el("div", { class: "self-identity" },
      el("div", { class: "self-name" }, el("h2", {}, "这台设备"), display, form),
      el("span", { class: "mono", id: "self-device-id" }, dev.id)),
    copy, err,
  );
}

function renderTools(tab = "") {
  if (SETTINGS_TABS.some(([id]) => id === tab)) settingsTab = tab;
  closePlugins();
  unmountLogin();
  const link = cur();
  const out = el("div", { class: "cursor-summary", "aria-live": "polite" });
  const known = knownStatus(link); // what an earlier page read stands in while the node is away, marked with its time
  if (statusHost === "cursor") paintCursorSummary(out, known.status, link.statusError, link.ready ? 0 : known.at);
  else paintHostSummary(out, statusHost, link);
  const dev = state.device;
  pluginPanel = mountPluginSection({
    el,
    device: dev,
    call: (action, args) => link.call(action, args),
    now: () => Date.now(),
    schedule: (fn, ms) => setTimeout(fn, ms),
    cancel: (id) => clearTimeout(id),
  });
  const statusCard = el(
    "section",
    { id: "tools-status" },
    el("div", { class: "head" }, el("h2", {}, "状态"), el("button", { class: "btn small", type: "button", onclick: (event) => busy(event.currentTarget, async () => {
      if (!link.ready) throw new Error(conn.NOT_CONNECTED);
      const host = statusHost;
      await refreshStatus(true);
      if (cur() !== link || host !== statusHost) return;
      if (host !== "cursor") return loadHostStatus(link, host, true);
      if (link.statusError) {
        const failed = new Error("没读到 Cursor 状态：" + errorText(link.statusError));
        failed.hint = errorRawMuted(link.statusError);
        throw failed;
      }
    }) }, "刷新")),
    statusTabs(link),
    out,
    el("div", { id: "execution-setting", hidden: true }),
    el("div", { class: "cursor-status-extra", hidden: statusHost !== "cursor" },
      patchAlert(link, dev, known.status),
      autoResumeControl(link, dev),
    ),
  );
  const restartCard = el("section", { id: "tools-restart", class: "tools-danger-card" },
    el("h2", {}, "重启应用"),
    el("p", { class: "hint" }, "正在生成的回复会中断。"),
    actionGroup("重启应用", HOST_IDS.filter(id => HOSTS[id].actions.restart).map(id => {
      const host = hostOf(id);
      return actionButton("重启 " + host.label, {
        id: "tools-" + id + "-restart", variant: "danger", "data-needs-node": true,
        onclick: async (event) => {
          const button = event.currentTarget;
          const confirmed = await askConfirm(`重启「${link.node.name || "当前电脑"}」上的 ${host.label}？正在生成的回复会中断。`, { title: "重启应用", accept: "确认重启" });
          if (!confirmed || !button.isConnected || cur() !== link) return;
          busy(button, async () => {
            const result = await tapCall(link, host.actions.restart, id === "cursor" ? {} : { confirm: true });
            if (!result?.restarted) throw new Error("未确认应用已重启，请检查电脑状态");
            toast(`${host.label} 已重启`);
            if (id === "cursor") void refreshStatus();
            else if (cur() === link) void loadHostStatus(link, id, false);
          });
        },
      });
    }), { balanced: true }));
  view().replaceChildren(
    el("h1", {}, "设置"),
    settingsTabs(),
    toolsGroup(
      "device",
      selfDeviceSection(link),
      motionSetting(),
      pushSection(),
    ),
    toolsGroup(
      "runtime",
      statusCard,
    ),
    toolsGroup(
      "devices",
      el("div", { id: "settings-devices" }),
    ),
    toolsGroup(
      "accounts",
      mountLogin({
        el,
        links,
        cur,
        device: state.device,
        callGuarded,
        askConfirm,
        toast,
        busy,
      }),
      shareToolsSection(link),
    ),
    toolsGroup(
      "plugins",
      el("section", { id: "tools-builtin" }, el("h2", {}, "内置插件 · Cursor"),
        subagentControl(link, dev), patchFeatureControl(link, dev)),
      pluginPanel.section,
    ),
    toolsGroup(
      "maintenance",
      passkeysAvailable() ? passkeySection() : null,
      restartCard,
    ),
  );
  renderDevices();
  paintExecution(link);
  void pluginPanel.load();
  if (statusHost !== "cursor" && link?.ready && !link.hostSeen?.[statusHost]) void loadHostStatus(link, statusHost, false);
  paintPushGaps();
}

function adapterLine(c) {
  if (!c || !c.adapter) return "还没读到 Cursor 状态";
  const a = c.adapter;
  return [
    `Cursor ${c.version || a.version || "?"}`,
    a.patched ? "已打补丁" : "未打补丁",
    a.verified ? "校验通过" : "未校验",
    c.bridge_connected ? "旁路已连接" : "旁路未连接",
  ].join(" · ");
}

// --- auto-resume -------------------------------------------------------------
// The computer's 自动续跑 switch and how long a question may go unanswered
// (policy.set). What it is comes with cursor.status and every
// policy.changed; a device paired before the switch existed is refused until
// the computer grants it, and the line under the switch says how.

const QUESTION_WAITS = [["0", "不跳过"], ["5m", "5 分钟"], ["10m", "10 分钟"], ["30m", "30 分钟"]];
// how long a request handed to the originating agent may wait for it before it goes to the phone (origin_fallback)
const ORIGIN_FALLBACKS = [["2m", "2 分钟"], ["5m", "5 分钟"], ["10m", "10 分钟"], ["30m", "30 分钟"]];

function waitLabel(v) {
  const m = /^(\d+)([mh])$/.exec(v || "");
  return m ? `${m[1]} ${m[2] === "h" ? "小时" : "分钟"}` : v;
}

// policyOf is the switch as last heard from the node: a policy.changed, a
// policy.set answer, or cursor.status (the kept one while the node is away).
function policyOf(link) {
  return link.policy || knownStatus(link).status?.auto_resume || null;
}

function takePolicy(link, p) {
  if (p && typeof p.cursor_subagent_variants === "boolean") takeSubagents(link, p.cursor_subagent_variants);
  if (!p || typeof p.auto_resume !== "boolean") return;
  link.policy = p;
  if (link.cursor) link.cursor.auto_resume = p;
  if (link === cur()) paintAutoResume(link);
}

// waitChoice adds a choice of a wait to the segmented control box, whose
// hidden select holds the value.
function waitChoice(box, select, value, text, name = "question-wait-choice") {
  const radio = el("input", { type: "radio", name, value });
  radio.addEventListener("change", () => {
    if (!radio.checked || select.value === value) return;
    select.value = value;
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
  select.append(el("option", { value }, text));
  box.append(el("label", { class: "host-segment" }, radio, el("span", {}, text)));
}

function autoResumeControl(link, dev) {
  const control = el("button", { id: "auto-resume", class: "motion-toggle", type: "button", role: "switch", "aria-checked": "false", "aria-labelledby": "auto-resume-label", "aria-describedby": "auto-resume-hint auto-resume-state", "data-needs-node": true }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  const select = menuSelect({ id: "question-wait-value", hidden: true, tabindex: "-1", "aria-hidden": "true" });
  const wait = el("fieldset", { id: "question-wait", class: "launch-host", "data-needs-node": true }, el("legend", { class: "visually-hidden" }, "提问没人回答时"), select);
  for (const [v, text] of QUESTION_WAITS) waitChoice(wait, select, v, text);
  const fallbackSelect = menuSelect({ id: "origin-fallback-value", hidden: true, tabindex: "-1", "aria-hidden": "true" });
  const fallback = el("fieldset", { id: "origin-fallback", class: "launch-host", "aria-describedby": "origin-fallback-hint", "data-needs-node": true }, el("legend", { class: "visually-hidden" }, "交给发起 agent 的请求没人答时"), fallbackSelect);
  for (const [v, text] of ORIGIN_FALLBACKS) waitChoice(fallback, fallbackSelect, v, text, "origin-fallback-choice");
  const grant = el("p", { id: "auto-resume-grant", class: "hint warn", hidden: "" });
  const set = (button, args) => busy(button, async () => {
    try {
      const p = await tapCall(link, "policy.set", args);
      grant.hidden = true;
      takePolicy(link, p);
      if ("auto_resume" in args) toast(p.auto_resume ? "已开启自动续跑" : "已关闭自动续跑");
    } catch (e) {
      paintAutoResume(link); // the control goes back to what the node has
      if (e && e.code === "unauthorized") {
        grant.textContent = `这台设备还不能改这台电脑的自动续跑：在电脑上运行 ${grantCommand(dev.id, "policy.get", "policy.set")}`;
        grant.hidden = false;
      }
      throw e;
    }
  });
  control.addEventListener("click", () => set(control, { auto_resume: control.getAttribute("aria-checked") !== "true" }));
  select.addEventListener("change", () => set(wait, { question_wait: select.value }));
  fallbackSelect.addEventListener("change", () => set(fallback, { origin_fallback: fallbackSelect.value }));
  const box = el("div", { class: "auto-resume" },
    el("div", { class: "motion-setting-row" }, el("div", {},
      el("p", { id: "auto-resume-label", class: "motion-setting-label" }, "自动续跑"),
      el("p", { id: "auto-resume-state", class: "hint", "aria-live": "polite" })), control),
    el("p", { id: "auto-resume-hint", class: "hint" }, "中断时优先用 Cursor 的 Resume，否则发送「继续」。达到上限后停止并通知你。"),
    el("p", { class: "motion-setting-label wait-label", "aria-hidden": "true" }, "提问没人回答时"),
    wait,
    el("div", { id: "origin-fallback-row", hidden: "" },
      el("p", { class: "motion-setting-label wait-label", "aria-hidden": "true" }, "交给发起 agent 的请求没人答时"),
      fallback,
      el("p", { id: "origin-fallback-hint", class: "hint" }, "优先让发起对话的代理处理，超时后通知你。")),
    grant);
  queueMicrotask(() => paintAutoResume(link));
  return box;
}

// paintAutoResume shows the switch of the node on show, if the 工具 page is.
function paintAutoResume(link) {
  const control = $("auto-resume");
  if (!control || link !== cur()) return;
  const wait = $("question-wait");
  const select = $("question-wait-value");
  const state = $("auto-resume-state");
  const p = policyOf(link);
  control.disabled = wait.disabled = !p;
  // a node that hands requests to the originating agent says how long it waits for it
  const fb = p && typeof p.origin_fallback === "string" ? p.origin_fallback : "";
  $("origin-fallback-row").hidden = !fb;
  if (fb) {
    const box = $("origin-fallback");
    const held = $("origin-fallback-value");
    if (![...held.options].some((o) => o.value === fb)) waitChoice(box, held, fb, waitLabel(fb), "origin-fallback-choice");
    held.value = fb;
    for (const radio of box.querySelectorAll("input")) radio.checked = radio.value === fb;
  }
  if (!p) {
    control.setAttribute("aria-checked", "false");
    state.textContent = knownStatus(link).status ? "这台电脑上的 tether 还没有自动续跑，升级后再用" : "还没读到";
    return;
  }
  control.setAttribute("aria-checked", String(p.auto_resume));
  const v = typeof p.question_wait === "string" ? p.question_wait : "0";
  if (![...select.options].some((o) => o.value === v)) waitChoice(wait, select, v, waitLabel(v));
  select.value = v;
  for (const radio of wait.querySelectorAll("input")) radio.checked = radio.value === v;
  state.textContent = `近 24 小时续跑 ${p.recoveries_24h || 0} 次`;
}

// --- subagent variants -------------------------------------------------------
// The computer's switch that lets Cursor's subagents use every non-Max
// variant of the models switched on in Cursor's settings
// (cursor.subagents.set, not in the default set). cursor.status brings it
// with how many agent windows apply it; policy.changed and the set answer
// bring the switch alone, so the window counts are dropped when it flips
// and come back with the next status read.

function subagentsOf(link) {
  return link.subagents || knownStatus(link).status?.subagent_variants || null;
}

function takeSubagents(link, on) {
  const was = subagentsOf(link);
  if (was && was.on === on) return;
  link.subagents = { on };
  if (link.cursor) link.cursor.subagent_variants = link.subagents;
  if (link === cur()) paintSubagents(link);
}

function subagentControl(link, dev) {
  const control = el("button", { id: "subagent-variants", class: "motion-toggle", type: "button", role: "switch", "aria-checked": "false", "aria-labelledby": "subagent-variants-label", "aria-describedby": "subagent-variants-hint subagent-variants-state", "data-needs-node": true }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  const grant = el("p", { id: "subagent-variants-grant", class: "hint warn", hidden: "" });
  control.addEventListener("click", () => busy(control, async () => {
    const on = control.getAttribute("aria-checked") !== "true";
    try {
      const r = await tapCall(link, "cursor.subagents.set", { on });
      grant.hidden = true;
      takeSubagents(link, !!r?.on);
      toast(r?.on ? "已开启：子代理可选全部变体" : "已关闭：子代理只用 Cursor 默认的变体");
      setTimeout(() => { if (link === cur()) void refreshStatus(); }, 2000);
    } catch (e) {
      paintSubagents(link);
      if (e && e.code === "unauthorized") {
        grant.textContent = `这台设备还不能改这项设置：在电脑上运行 ${grantCommand(dev.id, "cursor.subagents.set")}`;
        grant.hidden = false;
      }
      throw e;
    }
  }));
  const box = el("div", { class: "subagent-variants" },
    el("div", { class: "motion-setting-row" }, el("div", {},
      el("p", { id: "subagent-variants-label", class: "motion-setting-label" }, "子代理可选全部变体"),
      el("p", { id: "subagent-variants-state", class: "hint", "aria-live": "polite" })), control),
    el("p", { id: "subagent-variants-hint", class: "hint" }, "只含 Cursor 设置里已打开的模型，不含 Max；fast 等变体更贵"),
    grant);
  queueMicrotask(() => paintSubagents(link));
  return box;
}

function paintSubagents(link) {
  const control = $("subagent-variants");
  if (!control || link !== cur()) return;
  const state = $("subagent-variants-state");
  const s = subagentsOf(link);
  control.disabled = !s;
  if (!s) {
    control.setAttribute("aria-checked", "false");
    state.textContent = knownStatus(link).status ? "这台电脑上的 tether 还没有这项设置，升级后再用" : "还没读到";
    return;
  }
  control.setAttribute("aria-checked", String(!!s.on));
  state.textContent = s.windows > 0 ? `${s.windows_applied || 0}/${s.windows} 个窗口已生效` : "";
}

// --- 扩展能力 ----------------------------------------------------------------
// The optional patches tether may write into the computer's Cursor: one
// switch (cursor.patch.feature name "extension") and, under it, each switch
// point the node lists in cursor.status patch_features, ticked one by one.
// The list comes from those keys; PATCH_FEATURE_NAME only translates them
// (and puts the known ones first), an unknown name shows as it is. A node
// without patch_extension predates the switch: the switch row stays hidden
// and the points act as if it were on. While the switch is off the points
// grey and keep their ticks; a tap on one says to turn the switch on first.

const PATCH_FEATURE_CONFIRM = "这次会改电脑上的 Cursor 应用包，并在 macOS 上重签。正在生成的回复会中断。";
const PATCH_FEATURE_NAME = { "molten-login": "登录通道", "token-deliver": "热切换账号", "molten-shortcode": "短码切模型", "molten-model-chip": "模型按钮同步" };
const PATCH_FEATURE_STATE = { off: "关", applied: "已开", "pending-restart": "已开，重启 Cursor 后生效", "unsupported-build": "这个 Cursor 版本用不了", failed: "没打上", held: "已勾选，扩展能力关着", "needs-molten-shortcode": "先开短码切模型" };
const PATCH_EXTENSION_OFF = "先打开上面的「扩展能力」总开关";

function patchFeatureLabel(name) {
  return PATCH_FEATURE_NAME[name] || name;
}

function patchFeatureStateText(st) {
  if (PATCH_FEATURE_STATE[st]) return PATCH_FEATURE_STATE[st];
  if (st.startsWith("needs-") && st.length > "needs-".length) return "先开" + patchFeatureLabel(st.slice("needs-".length));
  return st;
}

function patchFeatureNames(features) {
  if (!features || typeof features !== "object") return [];
  const keys = Object.keys(features).filter((k) => typeof features[k] === "string");
  const known = Object.keys(PATCH_FEATURE_NAME);
  return [...known.filter((k) => keys.includes(k)), ...keys.filter((k) => !known.includes(k))];
}

// patchFeatureRow makes one switch point's row for the tools page on show;
// patchFeatureControl sets it, paintPatchFeatures calls it when the node's
// list changes.
let patchFeatureRow = null;

function patchFeatureControl(link, dev) {
  const grant = el("p", { id: "patch-feature-grant", class: "hint warn", hidden: "" });
  // write asks the two sentences, then sends; cancel still writes, without the restart
  const write = async (name, on) => {
    const restart = await askConfirm(PATCH_FEATURE_CONFIRM, { title: "改应用包并重签？", accept: "确认并重启" });
    try {
      const r = await tapCall(link, "cursor.patch.feature", { name, on, restart });
      grant.hidden = true;
      return { r: r || {}, restart };
    } catch (e) {
      paintPatchFeatures(link);
      if (e && e.code === "unauthorized") {
        grant.textContent = `这台设备还不能开关扩展能力：在电脑上运行 ${grantCommand(dev.id, "cursor.patch.feature")}`;
        grant.hidden = false;
      }
      throw e;
    }
  };
  const ext = el("button", {
    id: "patch-extension",
    class: "motion-toggle",
    type: "button",
    role: "switch",
    "aria-checked": "false",
    "aria-labelledby": "patch-extension-label",
    "aria-describedby": "patch-extension-state",
    "data-needs-node": true,
  }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  ext.addEventListener("click", () => busy(ext, async () => {
    const on = ext.getAttribute("aria-checked") !== "true";
    const { r, restart } = await write("extension", on);
    if (link.cursor) link.cursor.patch_extension = r.status ? r.status === "on" : on;
    paintPatchFeatures(link);
    toast(restart && r.restarted ? "已写入，Cursor 已重启" : "已写入，重启 Cursor 后生效");
    if (link === cur()) void refreshStatus();
  }));
  patchFeatureRow = (name) => {
    const control = el("button", {
      id: "patch-feature-" + name,
      class: "motion-toggle patch-check",
      type: "button",
      role: "switch",
      "aria-checked": "false",
      "aria-labelledby": "patch-feature-label-" + name,
      "aria-describedby": "patch-feature-state-" + name,
      "data-feature": name,
      "data-needs-node": true,
    }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
    control.addEventListener("click", () => {
      if (control.getAttribute("aria-disabled") === "true") {
        toast(PATCH_EXTENSION_OFF);
        return;
      }
      void busy(control, async () => {
        const on = control.getAttribute("aria-checked") !== "true";
        const { r, restart } = await write(name, on);
        if (link.cursor) {
          link.cursor.patch_features = link.cursor.patch_features || {};
          if (typeof r.status === "string") link.cursor.patch_features[name] = r.status;
        }
        paintPatchFeatures(link);
        toast(restart && r.status === "applied" ? "已开关，Cursor 已重启" : "已写入，重启 Cursor 后生效");
        // a point another one needs changes that one's state too
        if (link === cur()) void refreshStatus();
      });
    });
    return el("div", { class: "motion-setting-row", "data-feature": name }, el("div", {},
      el("p", { id: "patch-feature-label-" + name, class: "motion-setting-label", title: name }, patchFeatureLabel(name)),
      el("p", { id: "patch-feature-state-" + name, class: "hint", "aria-live": "polite" })), control);
  };
  const box = el("div", { id: "patch-features", class: "patch-features", role: "group", "aria-labelledby": "patch-features-title" },
    el("p", { id: "patch-features-title", class: "motion-setting-label" }, "扩展能力"),
    el("div", { id: "patch-extension-row", class: "motion-setting-row", hidden: "" }, el("div", {},
      el("p", { id: "patch-extension-label", class: "motion-setting-label" }, "总开关"),
      el("p", { id: "patch-extension-state", class: "hint", "aria-live": "polite" })), ext),
    el("div", { id: "patch-feature-list", class: "patch-feature-list" }),
    el("p", { id: "patch-feature-empty", class: "hint" }, "还没读到扩展能力状态"),
    el("p", { id: "patch-features-hint", class: "hint" },
      el("span", { id: "patch-extension-hint", hidden: "" }, "关闭后保留勾选。"),
      "需在电脑上单独授权：",
      el("span", { class: "mono" }, grantCommand(dev.id, "cursor.patch.feature"))),
    grant);
  queueMicrotask(() => paintPatchFeatures(link));
  return box;
}

function paintPatchFeatures(link) {
  const box = document.getElementById("patch-features");
  if (!box || link !== cur()) return;
  const st = link.cursor || null;
  const unreadable = !!st && st.resign === "unreadable";
  const features = st && st.patch_features && typeof st.patch_features === "object" ? st.patch_features : null;
  const hasSwitch = !!st && typeof st.patch_extension === "boolean";
  const extOn = hasSwitch ? st.patch_extension : true;

  const ext = $("patch-extension");
  $("patch-extension-row").hidden = !hasSwitch;
  $("patch-extension-hint").hidden = !hasSwitch;
  if (hasSwitch) {
    ext.disabled = unreadable;
    ext.setAttribute("aria-checked", String(!unreadable && extOn));
    $("patch-extension-state").textContent = unreadable ? "读不到" : extOn ? "" : "已暂停应用所选补丁";
  }

  const list = $("patch-feature-list");
  const names = unreadable ? [] : patchFeatureNames(features);
  const shown = [...list.children].map((row) => row.dataset.feature);
  if (patchFeatureRow && (shown.length !== names.length || shown.some((n, i) => n !== names[i]))) {
    list.replaceChildren(...names.map((name) => patchFeatureRow(name)));
  }
  list.dataset.off = String(!extOn);
  const empty = $("patch-feature-empty");
  empty.hidden = names.length > 0;
  empty.textContent = unreadable ? "读不到" : "还没读到扩展能力状态";
  for (const name of names) {
    const control = document.getElementById("patch-feature-" + name);
    const state = document.getElementById("patch-feature-state-" + name);
    if (!control || !state) continue;
    const word = features[name];
    if (control.dataset.state !== "loading") control.disabled = false;
    control.setAttribute("aria-checked", String(word !== "off"));
    control.setAttribute("aria-disabled", String(!extOn));
    state.textContent = patchFeatureStateText(word);
  }
}

// The bridge patch used to be its own card. It now sits on the Cursor status
// tab, and only while the install is missing a patch or the check failed.
function patchNeedsNotice(status) {
  const adapter = status?.adapter;
  return !!adapter && (!adapter.patched || !adapter.verified);
}

function paintPatchNotice(status) {
  const box = document.querySelector(".patch-alert");
  if (!box) return;
  const line = $("patch-state");
  if (line) line.textContent = adapterLine(status);
  const title = box.querySelector(".patch-alert-title");
  if (title) title.textContent = status?.adapter?.patched ? "补丁有问题" : "还没打补丁";
  const apply = box.querySelector("[data-patch-apply] .action-label");
  if (apply) apply.textContent = (status?.adapter?.patched) ? "重新打补丁" : "打补丁";
  box.hidden = !patchNeedsNotice(status);
}

function patchAlert(link, dev, status) {
  const line = el("p", { id: "patch-state", class: "hint" }, adapterLine(status));
  const out = el("pre", { class: "out", "aria-live": "polite", hidden: "" });
  const run = async (op) => {
    let r;
    try {
      r = await link.call(hostOf("cursor").actions.patch, { op });
    } catch (e) {
      if (e.code === "unauthorized") throw new Error(`这台设备没有打补丁的权限：在电脑上运行 tether devices grant ${dev.id} cursor.patch`);
      throw e;
    }
    out.textContent = (r.problems || []).length ? r.problems.join("\n") : (r.files || []).map((f) => `${f.state}  ${f.path}`).join("\n");
    out.hidden = !out.textContent;
    await refreshStatus().catch(() => {});
    const shown = link.cursor || status;
    if (shown?.adapter && r.patched && !shown.adapter.patched) shown.adapter.patched = true;
    paintPatchNotice(link.cursor || shown);
    return r;
  };
  return el("details", { class: "patch-alert", hidden: !patchNeedsNotice(status) },
    el("summary", { class: "patch-alert-title" }, status?.adapter?.patched ? "补丁有问题" : "还没打补丁"),
    line,
    actionGroup("补丁操作", [
      actionButton("检查", { onclick: (e) => busy(e.currentTarget, async () => { const r = await run("verify"); toast(r.verified ? "补丁完好" : r.patched ? "补丁有问题，可以重新打" : "还没打补丁"); }) }),
      actionButton(status?.adapter?.patched ? "重新打补丁" : "打补丁", { "data-patch-apply": true, onclick: async (e) => { const button = e.currentTarget; if (await askConfirm("给电脑上的 Cursor 打补丁？会换一把新的桥密钥。")) busy(button, async () => {
        const r = await run("apply");
        if (!r.verified) throw new Error("补丁写入了，但校验没过");
        if (!button.isConnected || cur() !== link) return;
        if (await askConfirm("补丁已写入，Cursor 重启后才生效。现在重启？正在生成的回复会中断。")) {
          const s = await link.call(hostOf("cursor").actions.restart, {});
          toast(`Cursor 已重启（pid ${s.pid}）`);
        } else toast("补丁已写入，下次重启 Cursor 生效");
      }); } }),
    ]),
    out);
}

function forgetNode(link) {
  dropLink(link);
  store.dropNodeCache(localStorage, link.node.id);
  dropImages(link.node.id);
  store.removeNode(state, link.node.id);
  save();
  if (!nav.go("#/")) render();
}

// --- start -----------------------------------------------------------------

// boot: the shell's worker, then the links at once (the key loads
// meanwhile), then the page. The worker serves the shell from its cache;
// asking it for an update on every load is how a new version is found.
async function boot() {
  const uiSurfaces = "body > .bar, #node-menu, #attention, #stack, #tabs, #toast, .local-dialog, .scan-dialog, .duty-zoom, .image-view";
  const applyUI = () => {
    for (const surface of document.querySelectorAll(uiSurfaces)) {
      if (toneEnabled()) toneTree(surface);
      else classicTree(surface);
    }
    for (const box of document.querySelectorAll("#stack .list-hosts")) {
      if (toneEnabled()) syncHostSelection(box, true);
      else for (const tab of box.querySelectorAll("[data-clipped]")) tab.removeAttribute("data-clipped");
    }
    window.dispatchEvent(new Event("resize"));
  };
  applyUI();
  document.addEventListener("tether-ui-changed", applyUI);
  desktopLayout.addEventListener("change", () => toneTree($("node-menu")));
  new MutationObserver((records) => {
    for (const record of records) {
      for (const node of record.type === "attributes" ? [record.target] : record.addedNodes) {
        if (node.nodeType !== Node.ELEMENT_NODE || !node.closest(uiSurfaces)) continue;
        if (toneEnabled()) {
          if (record.type === "attributes") toneElement(node);
          else toneTree(node);
        } else classicTree(node);
      }
    }
  }).observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ["class"] });
  $("ui-switch").addEventListener("click", (event) => {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    try { conn.flush(); store.flush(localStorage); } catch {}
    const destination = new URL(location.href);
    const mode = toneEnabled() ? "classic" : "tone";
    destination.searchParams.set("ui", mode);
    history.replaceState(history.state, "", destination);
    document.dispatchEvent(new CustomEvent("tether-ui-request", { detail: mode }));
  });
  if ("serviceWorker" in navigator && window.isSecureContext) {
    // a new shell took over: the next cold open loads it (iOS ends a page
    // left in the background often). A page in use is not reloaded for it:
    // going hidden includes a glance at Notification Center or the app
    // switcher, and coming back to a fresh page reads as a crash. Only a
    // page left on the list, visible, with no input for about 10 minutes
    // and nothing being written (a message, a pairing code, a confirm
    // draft; host radios and other non-text controls do not count) or a
    // button's work in progress reloads. pagehide is a navigation or
    // teardown: reload there cancels the navigation (a white page). The
    // listener is always on: a controller that appears after boot (the
    // first claim, or a reload before the worker reattaches) must still be
    // able to ask.
    const IDLE_MS = 10 * 60 * 1000;
    let pending = false;
    let unloading = false;
    let lastInput = Date.now();
    let idleTimer = 0;
    window.addEventListener("pagehide", () => { unloading = true; }, true);
    window.addEventListener("pageshow", () => { unloading = false; });
    const noteInput = () => { lastInput = Date.now(); };
    document.addEventListener("pointerdown", noteInput, true);
    document.addEventListener("keydown", noteInput, true);
    document.addEventListener("input", noteInput, true);
    document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") noteInput(); });
    const writing = () => {
      if (document.querySelector("button[data-state=loading]")) return true;
      const page = document.getElementById("view")?.dataset.page;
      if (page === "pair" || page === "confirm" || page === "share-confirm") return true;
      const root = document.getElementById("view") || document;
      for (const f of root.querySelectorAll("textarea, input")) {
        const t = (f.type || "text").toLowerCase();
        if (t === "radio" || t === "checkbox" || t === "hidden" || t === "button" || t === "submit" || t === "reset" || t === "range" || t === "file") continue;
        if (String(f.value || "").trim()) return true;
      }
      return false;
    };
    const idleMs = () => {
      const n = Number(window.__tetherIdleMs);
      return n > 0 && n < IDLE_MS * 10 ? n : IDLE_MS;
    };
    const onList = () => {
      const h = location.hash;
      if (h.startsWith("#pair=") || h.startsWith("#share=")) return false;
      if (h !== "#/" && h !== "" && h !== "#") return false;
      // the unpaired pairing form also lives at #/; only the list view is a
      // safe takeover point.
      return document.getElementById("view")?.dataset.page === "list";
    };
    // the heartbeat is marked clean first: the next open does not report
    // this reload as a killed page.
    const flushAndReload = () => {
      try { conn.flush(); } catch { /* drafts may still sit in the box */ }
      try { store.flush(localStorage); } catch { /* cache write is best-effort */ }
      hbBeat(true);
      location.reload();
    };
    // a timer that fires well after it was due ran in a page that was
    // suspended meanwhile: coming back counts as input, not as idle.
    const armIdle = () => {
      clearTimeout(idleTimer);
      const wait = idleMs();
      const due = Date.now() + wait;
      idleTimer = setTimeout(() => {
        if (!pending || unloading) return;
        if (Date.now() - due > 5000) noteInput();
        // a pairing or share fragment is not the list: taking it out of the
        // address leaves #/ and would look like a trip back to the list.
        const ready = document.visibilityState === "visible" && onList() && !writing() && !pendingLink && !pendingShare && state && state.nodes.length && Date.now() - lastInput >= wait;
        if (!ready) {
          armIdle();
          return;
        }
        pending = false;
        flushAndReload();
      }, wait);
    };
    const reload = () => {
      if (pending || unloading) return;
      pending = true;
      armIdle();
    };
    // the first controllerchange is this document's worker claiming, not a
    // newer shell; reload then races pairing and paints a white page.
    let claimed = !!navigator.serviceWorker.controller;
    navigator.serviceWorker.addEventListener("controllerchange", () => {
      diagnostics?.record("update");
      if (!claimed) {
        claimed = true;
        return;
      }
      reload();
    });
    try { window.__tetherNewShell = reload; } catch { /* tests call this; the page does not */ }
    worker = navigator.serviceWorker.register("/sw.js", { updateViaCache: "none" }).catch(() => {
      diagnostics?.record("worker");
      return null;
    });
  }
  $("node-switch").addEventListener("click", toggleNodeMenu);
  conn.mount({ status: $("status"), bar: $("status").closest(".bar"), retry: () => cur()?.retryNow(), refresh: showStatus, say: (text) => toast(text) });
  origin = await whichOrigin();
  document.documentElement.dataset.origin = origin;
  state = store.load(localStorage, location.origin);
  takeNodeFragment();
  if (state && state.nodes.length) requestPersistence();
  const signing = loadSigner();
  startLinks();
  const offer = (link) => {
    if (!link) return;
    if (origin === "relay") pendingLink = link;
    else toast("配对链接要在外网页面（relay）上打开；这里用 8 位配对码", "error");
  };
  const offerShare = (link) => {
    if (!link) return;
    if (origin === "relay") pendingShare = link;
    else toast("分享链接要在外网页面（relay）上打开", "error");
  };
  window.removeEventListener("hashchange", takeEarlyFragment);
  offerShare(shareFragment);
  shareFragment = "";
  offer(pairFragment);
  pairFragment = "";
  // nav.js takes the page's navigation from here: the history (a page entered from the list is one entry
  // above it, and the way back pops it), the layers of the views, and how a change of view is shown. It calls
  // back on every change of address, the browser's or its own.
  // First paint is from the cache, before the key finishes loading: a slow
  // IndexedDB after a back_forward must not leave a white stack.
  nav.start({
    changed: () => {
      offerShare(takeShareFragment());
      offer(takePairFragment());
      const switched = takeNodeFragment();
      render();
      if (switched) {
        showStatus();
        renderAttention();
        refreshStatus();
      }
    },
    isList: (hash) => {
      const h = String(hash || "");
      if (h.startsWith("#pair=") || h.startsWith("#share=")) return false;
      return route(hash).name === "list";
    },
    listKey,
    paintList: paintListView,
    wide: () => desktopLayout.matches,
    reduced: motionReduced,
    again: () => viewHome(),
    recovered: (why) => metrics.recover(why),
  });
  // gesture.js: the swipe back from the left edge (nav.js moves the views), a sideways swipe that changes the
  // list's host tab, a swipe to the left that leaves a conversation for the one above it, a sheet dragged
  // down, a pull on the list that runs its own refresh (while the node is away it only says so, as a held
  // control does), the keyboard put away by a drag on the messages, a tap on the title.
  gesture.start({
    refresh: () => route().name === "notices" ? refreshNotices() : listRefresh?.(),
    away: conn.away,
    held: conn.held,
    reduced: motionReduced,
    home: viewHome,
    shiftList,
    previewList,
    popLevel,
  });
  bindDeck();
  document.addEventListener("visibilitychange", () => metrics.visibility());
  setInterval(refreshStatus, 30000);
  // The page's own look at its links (conn.js): a link that heard nothing for a while is asked the cheapest
  // read the page makes, and one that does not answer is given up; coming back to the front and the network
  // coming back retry broken paths without resetting offline or busy backoff. Once the node refused cursor.status on
  // this connection it is not sent again, and the subscription every connection starts with stands in for it.
  // The status it answers brings the node's counts of each host's conversations too.
  conn.watch({
    links: () => links,
    ask: async (l) => {
      for (const action of [hostOf("cursor").actions.status, "conversation.subscribe"]) {
        try {
          const heard = l.hostsHeard;
          const answer = await callGuarded(l, action, {}, state.device.id);
          if (action === hostOf("cursor").actions.status) {
            takeHosts(l, answer, heard);
            noteMoltenControl(l, answer && answer.molten);
          }
          return true;
        } catch (e) {
          if (!e || !e.guarded) return !conn.notConnected(e); // an answer of any kind, or a link that is gone already
        }
      }
      return false; // neither could be sent: silence then says nothing
    },
    drop: (l) => l.drop(),
    retry: (l) => l.retryNow(true),
    shown: () => links.forEach(linkShown),
  });
  render();
  bootState = "ready";
  diagnostics?.ready();
  await signing;
  if (keyProblem) {
    for (const l of links.splice(0)) l.close();
    render();
  }
  if (worker) worker.then(reg => reg && reg.update().catch(() => diagnostics?.record("worker")));
}

function closeLocalDialog(dialog,value) {
  if(dialog.dataset.closing) return;
  dialog.dataset.closing='true';
  for(const control of dialog.querySelectorAll('button,input,select')) control.disabled=true;
  const finish=()=>{ if(dialog.open) dialog.close(value); };
  if(motionReduced() || dialog.classList.contains("workspace-dropdown") || getComputedStyle(dialog).animationName === "none"){ finish(); return; }
  let done=false;
  const once=()=>{ if(done) return; done=true; finish(); };
  dialog.addEventListener('animationend',once,{once:true});
  setTimeout(once,200);
}
// askConfirm asks once; opts.title, opts.accept and opts.tone ("primary" for
// a step that is not destructive) override what the message implies.
function askConfirm(message, opts = {}) {
  if(document.querySelector('dialog[open]')) return Promise.resolve(false);
  return new Promise(resolve=>{
    const previous=document.activeElement;
    const owner=cur(), routeHash=location.hash;
    let canceled=false;
    const title=opts.title||(message.includes('密钥？')?'删除本机密钥？':message.includes('更新到')?'更新？':(message.includes('撤销本机')||message.includes('只在本机忘掉'))?'取消配对？':message.startsWith('撤销')?'撤销设备？':message.startsWith('忘记')?'忘记这台电脑？':message.includes('打补丁')?(cur()?.cursor?.adapter?.patched?'重新打补丁？':'安装补丁？'):'重启 Cursor？');
    const cancel=el('button',{class:'btn',type:'button',autofocus:true},'取消');
    const accept=el('button',{class:`btn ${opts.tone==='primary'?'primary':'danger'}`,type:'button'},opts.accept||'确认'+title.replace('？',''));
    const dialog=el('dialog',{class:'local-dialog confirm-dialog','aria-labelledby':'confirm-title','aria-describedby':'confirm-message'},
      el('h2',{id:'confirm-title'},title),el('p',{id:'confirm-message',class:'hint'},message),el('div',{class:'dialog-actions'},cancel,accept));
    cancel.addEventListener('click',()=>closeLocalDialog(dialog,'cancel'));
    accept.addEventListener('click',()=>closeLocalDialog(dialog,'confirm'));
    dialog.addEventListener('cancel',e=>{e.preventDefault();closeLocalDialog(dialog,'cancel');});
    const onRoute=()=>{canceled=true;closeLocalDialog(dialog,'cancel');};
    window.addEventListener('hashchange',onRoute);
    dialog.addEventListener('close',()=>{
      window.removeEventListener('hashchange',onRoute);
      const confirmed=!canceled&&dialog.returnValue==='confirm'&&cur()===owner&&location.hash===routeHash&&previous?.isConnected; dialog.remove();
      if(previous?.isConnected) previous.focus({preventScroll:true}); resolve(confirmed);
    },{once:true});
    document.body.append(dialog); dialog.showModal(); cancel.focus({preventScroll:true});
  });
}
// Which host the 工具 status card is showing. Cursor keeps the card the
// page already had; Codex and Kiro are read when their tab is opened.
let statusHost = "cursor";

function statusTabs(link) {
  const bar = el("div", { class: "status-tabs status-host-tabs", role: "tablist", "aria-label": "状态" });
  bar.addEventListener("pointerdown", () => { bar.dataset.pointer = ""; });
  bar.addEventListener("keydown", event => {
    if (event.key !== "Escape") delete bar.dataset.pointer;
  });
  bar.addEventListener("focusout", event => {
    if (!bar.contains(event.relatedTarget)) delete bar.dataset.pointer;
  });
  for (const id of HOST_IDS) {
    const tab = el("button", { type: "button", class: "status-tab", role: "tab", "data-host": id, "aria-selected": String(id === statusHost) }, hostOf(id).label);
    tab.addEventListener("click", () => showStatusHost(link, id));
    bar.append(tab);
  }
  return bar;
}

function showStatusHost(link, host) {
  const previous = document.querySelector('.status-host-tabs [aria-selected="true"]');
  statusHost = host;
  paintExecution(link);
  for (const tab of document.querySelectorAll(".status-host-tabs .status-tab")) tab.setAttribute("aria-selected", String(tab.dataset.host === host));
  glideSelection(previous, document.querySelector('.status-host-tabs [aria-selected="true"]'));
  const extra = document.querySelector(".cursor-status-extra");
  if (extra) extra.hidden = host !== "cursor";
  const out = document.querySelector(".cursor-summary");
  if (!out) return;
  if (host === "cursor") {
    const known = knownStatus(link);
    paintCursorSummary(out, known.status, link.statusError, link.ready ? 0 : known.at);
    return;
  }
  paintHostSummary(out, host, link);
  if (link?.ready && !link.hostSeen?.[host]) void loadHostStatus(link, host, false);
}

const executionOptions = {
  codex: ["仅限 Tether 托管的下一轮，桌面接收的消息沿用桌面设置。", [
    ["standard", "标准", "工作区可写，默认断网，按需询问。"],
    ["network", "允许联网", "工作区可写并可联网；SSH 读取工作区外的密钥时仍可能需要批准。"],
    ["auto", "自动审查", "由 Codex 审查权限请求，保留工作区沙箱。"],
    ["full", "完全访问", "关闭沙箱和命令审批，已授权发送方可在电脑上直接执行命令。"],
  ]],
  cursor: ["仅限新建的 Molten 对话，工作区信任和手动审批优先。", [
    ["native", "跟随 Cursor", "使用 Cursor 和项目的权限设置。"],
    ["ask", "逐次询问", "每次运行命令前询问。"],
    ["sandbox", "工作区沙箱", "命令在工作区内执行，默认禁止联网。"],
    ["full", "完全访问", "关闭沙箱，允许直接执行命令。远程新建仍需受信任的项目或 Cursor 全局授权。"],
  ]],
  kiro: ["仅限新对话，需要 Kiro 提供「Approve for me」。", [
    ["native", "跟随 Kiro", "保留窗口设置。"],
    ["manual", "关闭自动审查", "未被规则允许的操作交给你确认。"],
    ["files", "按权限文件", "按 Kiro 权限文件决定是否自动审查。"],
    ["auto", "自动审查", "由 Kiro 判断规则未覆盖的操作，仍受组织策略限制。"],
  ]],
  dsh: ["仅限新对话，需要支持权限预设的 DSH 插件。", [
    ["native", "跟随 DSH", "使用 DSH 的默认预设。"],
    ["workspace", "工作区沙箱", "工作区可写，按需询问。"],
    ["full", "完全访问", "关闭沙箱和命令审批，已授权发送方可直接执行命令。"],
  ]],
  claude: ["仅影响 Tether 启动的 Claude Code 轮次，沿用本机已有规则。", [
    ["manual", "手动确认", "需要批准的操作逐次询问。"],
    ["plan", "规划模式", "分析并制定计划，不直接改动项目。"],
    ["acceptEdits", "允许编辑", "自动接受文件编辑，其他操作仍按本机规则确认。"],
    ["dontAsk", "不询问", "自动拒绝需要额外批准的操作，不是全部放行。"],
  ]],
  antigravity: ["仅影响 Tether 发送的终端命令偏好，最终由 Antigravity 决定。", [
    ["native", "跟随应用", "保留应用设置。"],
    ["ask", "询问", "关闭终端自动执行。"],
    ["sandbox", "沙箱执行", "优先在沙箱内运行命令。"],
    ["auto", "自动判断", "由应用判断哪些命令可自动执行。"],
    ["eager", "优先自动执行", "允许自动执行更多终端命令，不改变其他工具的权限。"],
  ]],
};

function paintExecution(link) {
  const box = $("execution-setting");
  const host = statusHost;
  if (!box || !Object.hasOwn(executionOptions, host)) return;
  const [scope, options] = executionOptions[host];
  const configured = link?.ready && !link.statusError && options.find(([mode]) => mode === link.cursor?.execution?.[host]);
  const unsupported = host === "dsh" && link?.hostSeen?.dsh?.status?.execution_supported === false;
  const key = JSON.stringify([host, configured?.[0], unsupported]);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  box.hidden = !configured;
  box.replaceChildren();
  if (!configured) return;
  const select = shareSelect("execution-mode", "预览执行权限", options, configured[0]);
  const line = el("p", { class: "hint", "aria-live": "polite" });
  const command = el("code", {});
  const copy = el("button", { type: "button", class: "btn small", onclick: async () => {
    if (await writeClipboard(command.textContent)) toast("已复制，在目标电脑的终端执行后刷新");
    else toast("请手动复制命令", "error");
  } }, "复制命令");
  const preview = el("div", { class: "execution-preview" }, command, copy);
  const permissions = host === "claude" && state.device?.id ? el("button", {
    type: "button", class: "btn small", onclick: async () => {
      const actions = HOSTS.claude.actions;
      const grant = grantCommand(state.device.id, actions.new, actions.send, actions.stop, actions.respond);
      if (await writeClipboard(grant)) toast("已复制，在目标电脑执行后本设备可新建、发送、停止和审批");
      else toast(grant, "error");
    },
  }, "复制本设备的对话与审批授权命令") : null;
  const update = () => {
    const choice = options.find(([mode]) => mode === select.value);
    preview.hidden = !choice || choice === configured;
    command.textContent = "";
    if (!choice) return;
    const [mode, , description] = choice;
    const confirm = mode === "full" || mode === "eager";
    const shared = (confirm || mode === "auto") && ["cursor", "kiro", "dsh"].includes(host);
    line.textContent = description + (shared ? "可发送的分享也会沿用此权限。" : "") + (preview.hidden ? "" : " 在目标电脑的终端执行后生效。");
    line.classList.toggle("warn", confirm);
    if (!preview.hidden) command.textContent = "tether execution " + host + " " + mode + (confirm ? " --confirm" : "");
  };
  select.addEventListener("change", update);
  box.append(el("div", { class: "motion-setting-row" },
    el("div", {}, el("strong", {}, "执行权限"), el("p", { class: "hint" }, "本机配置：" + configured[1])), select),
    el("p", { class: "hint" }, unsupported ? "请更新 DSH 插件并重启 DSH，当前插件不支持切换权限。" : scope), line, preview);
  if (permissions) box.append(permissions);
  update();
}

function hostRows(host, status) {
  if (host === "claude") return [
    ["Claude Code", status.enabled === false ? "已关闭" : status.cli ? "命令行可用" : "未找到命令行"],
    ["Magpie", status.magpie ? "已安装" : "未检测到"],
    ["任务", status.questions ? `待回答 ${status.questions}` : status.generating ? `生成中 ${status.generating}` : "空闲"],
  ];
  if (host === "codex") return [
    ["Codex", status.enabled === false ? "已关闭" : status.desktop ? "桌面已连接" : status.app_server ? "App Server 可用" : "桌面未连接"],
    ["安装", status.installed ? "已安装" : "未安装"],
    ["命令行", status.cli ? "可用" : "没有"],
    ...(status.managed_turns ? [["Tether 托管", String(status.managed_turns) + " 个对话"]] : []),
    ["任务", status.generating ? `生成中 ${status.generating}` : "空闲"],
  ];
  if (host === "dsh" || host === "antigravity") {
    const rows = [[hostOf(host).label, status.enabled === false ? "已关闭" : status.connected ? "已连接" : "未连接"]];
    if (host === "dsh") rows.push(["旁路", status.bridge_key ? (status.connected ? "已连接" : "未连接") : "没有钥匙"]);
    rows.push(["任务", status.generating ? `生成中 ${status.generating}` : status.questions ? `待回答 ${status.questions}` : "空闲"]);
    if (status.version) rows.push(["版本", String(status.version)]);
    return rows;
  }
  const connected = status.connected || 0;
  return [
    ["Kiro", status.enabled === false ? "已关闭" : connected ? "已连接" : "未连接"],
    ["窗口", String(status.windows || 0)],
    ["旁路", status.bridge_key ? (connected ? `已连 ${connected}` : "未连接") : "没有钥匙"],
    ["任务", status.generating ? `生成中 ${status.generating}` : status.open_requests ? `待回答 ${status.open_requests}` : "空闲"],
  ];
}

function paintHostSummary(out, host, link) {
  if (!out) return;
  const name = hostOf(host).label;
  const seen = link?.hostSeen?.[host];
  paintStatusBody(out, name, seen?.status, seen?.error, !link?.ready && seen?.status ? seen.at : 0, seen?.status ? hostRows(host, seen.status) : null);
}

async function loadHostStatus(link, host, manual) {
  const tickets = link.hostTicket || (link.hostTicket = {});
  const ticket = (tickets[host] || 0) + 1;
  tickets[host] = ticket;
  let status = link.hostSeen?.[host]?.status || null;
  let error = null;
  try {
    status = await callGuarded(link, hostOf(host).actions.status, {}, state.device.id, { manual: manual === true });
  } catch (e) {
    error = e;
  }
  if (tickets[host] !== ticket) return;
  const prev = link.hostSeen?.[host];
  link.hostSeen = link.hostSeen || {};
  link.hostSeen[host] = { status: status || prev?.status || null, error, at: error ? (prev?.at || 0) : Date.now() };
  if (link === cur() && statusHost === host) {
    paintHostSummary(document.querySelector(".cursor-summary"), host, link);
    paintExecution(link);
  }
  if (manual && error) throw new Error(`没读到 ${hostOf(host).label} 状态：` + errorText(error));
}

// at, when given, is when the status was read: the node is away, and what is shown is marked as from then.
function paintStatusBody(out, name, status, error, at, rows) {
  out.replaceChildren();
  if (at && status) out.append(el("p", { class: "hint cursor-summary-asof" }, `电脑没连上，下面是 ${conn.clock(at)} 读到的。`));
  else if (error) {
    const lead = status ? `这次没读到 ${name} 状态（${errorText(error)}），下面是上次读到的。` : `没读到 ${name} 状态：${errorText(error)}`;
    const line = el("p", { class: "hint warn" }, lead);
    const raw = errorRawMuted(error);
    if (raw) line.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
    out.append(line);
  }
  if (!status) { if (!error) out.append(el("p", { class: "hint" }, `还没读到 ${name} 状态`)); return; }
  out.append(el("dl", { class: "status-summary" }, ...rows.map(([key, value]) => el("div", {}, el("dt", {}, key), el("dd", {}, value)))));
}
function paintCursorSummary(out, status, error, at = 0) {
  const rows = status ? [["Cursor", status.running ? "运行中" : "未运行"], ["旁路", status.bridge_connected ? "已连接" : "未连接"], ["任务", status.generating ? "生成中" : "空闲"], ["版本", status.version || status.adapter?.version || "未知"]] : null;
  if (rows && status.molten && typeof status.molten === "object") {
    const reason = typeof status.molten.reason === "string" ? status.molten.reason : "";
    rows.push(["Molten 控制面", status.molten.control === true ? "已开" : reason ? `已关（${reason}）` : "已关"]);
  }
  paintStatusBody(out, "Cursor", status, error, at, rows);
  paintPatchNotice(status);
}
async function uiDirectoryProvider(link, path) {
  try {
    return await link.call("fs.directories", { path: path || "" });
  } catch (error) {
    if (error.code === "unauthorized") throw new Error("请确认电脑端已升级，并在电脑上授予这台设备 fs.directories 目录浏览权限");
    if (error.code === "unsupported") throw new Error("请先升级这台电脑上的 tether，再选择文件夹");
    throw error;
  }
}
async function chooseDirectory(link,initial='') {
  if(document.querySelector('dialog[open]')) return null;
  const previous=document.activeElement;
  const path=el('p',{class:'directory-path mono','aria-live':'polite'});
  const list=el('ul',{class:'directory-list','aria-label':'文件夹'});
  const back=el('button',{class:'btn small',type:'button'},'上一级');
  const cancel=el('button',{class:'btn',type:'button'},'取消');
  const select=el('button',{class:'btn primary',type:'button',disabled:true},'选择此文件夹');
  const dialog=el('dialog',{class:'local-dialog directory-dialog','aria-labelledby':'directory-title'},el('h2',{id:'directory-title'},'选择文件夹'),
    el('p',{class:'hint'},link.node.name),el('div',{class:'directory-heading'},back,path),list,el('div',{class:'dialog-actions'},cancel,select));
  let currentPath='',parentPath=null,request=0,selectedPath=null;
  async function load(next) {
    if(dialog.dataset.closing) return;
    const ticket=++request; select.disabled=true; back.disabled=true;
    list.replaceChildren(el('li',{class:'empty'},'读取文件夹…'));
    try {
      const data=await uiDirectoryProvider(link,next);
      if(ticket!==request||!dialog.open||dialog.dataset.closing) return;
      currentPath=data.path; parentPath=data.parent; path.textContent=displayPath(currentPath)||'电脑';
      back.disabled=parentPath===null; select.disabled=!currentPath;
      const dirs=data.directories||[];
      list.replaceChildren(...(dirs.length?dirs.map(entry=>el('li',{},el('button',{class:'directory-item',type:'button',onclick:()=>load(entry.path)},uiIcon('folder'),el('span',{},entry.name),uiIcon('chevron')))):[el('li',{class:'empty'},'没有子文件夹')]));
      if(data.truncated) list.append(el('li',{class:'hint'},'目录较多，仅显示部分文件夹'));
    } catch(error) {
      if(ticket!==request) return;
      const line=el('li',{class:'form-error'},errorText(error));
      const raw=errorRawMuted(error);
      if(raw) line.append(document.createTextNode(' '), el('span',{class:'hint'}, raw));
      list.replaceChildren(line);
    }
  }
  back.addEventListener('click',()=>load(parentPath));
  cancel.addEventListener('click',()=>closeLocalDialog(dialog,'cancel'));
  select.addEventListener('click',()=>{selectedPath=currentPath;++request;closeLocalDialog(dialog,'select');});
  dialog.addEventListener('cancel',e=>{e.preventDefault();closeLocalDialog(dialog,'cancel');});
  const onRoute=()=>{++request;closeLocalDialog(dialog,'cancel');};
  window.addEventListener('hashchange',onRoute);
  const result=new Promise(resolve=>dialog.addEventListener('close',()=>{
    window.removeEventListener('hashchange',onRoute);
    ++request; const selected=dialog.returnValue==='select'?selectedPath:null; dialog.remove();
    if(previous?.isConnected) previous.focus({preventScroll:true}); resolve(selected);
  },{once:true}));
  document.body.append(dialog); dialog.showModal(); cancel.focus({preventScroll:true}); load(initial); return result;
}
const pendingNew = new WeakMap();

function blankTitle(s) {
  const t = String(s || "").trim();
  return !t || t === "Untitled" || t === "未命名对话";
}

function firstLineTitle(prompt) {
  const line = String(prompt || "").split(/\r?\n/).map((part) => part.trim()).find(Boolean) || "";
  const chars = [...line];
  return chars.length > 48 ? `${chars.slice(0, 45).join("")}...` : line;
}

function rememberNewChat(link, host, id, prompt, workspace) {
  const title = firstLineTitle(prompt);
  const key = convKey(host, id);
  if (!pendingNew.has(link)) pendingNew.set(link, new Map());
  pendingNew.get(link).set(key, { title, prompt: String(prompt || ""), workspace: workspace || "" });
  if (link && title) link.titles.set(key, title);
}

// Use the thread's real geometry while the host allocates an id. Keep the original
// form mounted, including the selected model and unexpanded draft, until it accepts.
function previewLaunch(form, target, workspace, text) {
  const title = el("div", { class: "conv-title" }, el("h1", {}, firstLineTitle(text)),
    el("div", { class: "conv-meta" }, el("p", { class: "conv-sub" }, [baseName(workspace), hostOf(target).label].filter(Boolean).join(" · "))));
  const back = iconButton(el("a", { class: "btn back", href: "#/" }), "chevron", "返回");
  const head = el("div", { class: "head conv-head" }, back, title);
  const status = el("p", { class: "launch-status", role: "status" }, workMark(target), "正在创建对话…");
  const scroll = el("div", { class: "conversation-scroll launch-preview" },
    el("div", { class: "thread", "data-host": target }, el("div", { class: "bubble user" }, text), status));
  form.hidden = true;
  form.after(head, scroll);
  motionOnce(scroll);
  scroll.scrollTop = scroll.scrollHeight;
  return () => {
    head.remove();
    scroll.remove();
    form.hidden = false;
  };
}

async function uiRenderNew() {
  const link = cur();
  const workspace = menuSelect({ id: "ws", "aria-label": "工作区" });
  const hint = el("p", { class: "hint workspace-path", id: "workspace-hint", "aria-live": "polite" });
  const prompt = el("textarea", { id: "prompt", placeholder: "想在这个工作区做什么？", maxlength: 65536, required: true });
  const go = el("button", { class: "btn primary icon-button send-button", type: "submit", "aria-label": "新开对话", title: "新开对话" }, el("span", { class: "visually-hidden" }, "新开对话"), uiIcon("arrow"));
  let models = el("span");
  let picker = null;
  let short = null;
  let chosen = "", request = 0, targetRevision = 0;
  const hostControl = launchHostControl(link, "new-host", () => loadWorkspaces());
  const host = hostControl.querySelector(".menu-select");
  const form = el("form", { class: "new-chat-form" }, el("h1", {}, "新对话"),
    el("div", { class: "new-chat-target" }, hostControl,
      el("div", { class: "new-workspace" }, el("label", { for: "workspace-trigger", id: "workspace-label", class: "visually-hidden" }, "工作区"), workspaceControl(workspace))), hint,
    el("div", { class: "new-prompt" }, el("label", { for: "prompt", class: "visually-hidden" }, "提示词"), prompt,
      el("div", { class: "row new-prompt-actions" }, models, go)));
  form.addEventListener("submit", e => { e.preventDefault(); busy(go, async () => {
    const target = host.value;
    const spec = hostOf(target);
    if (target !== "cursor" && !workspace.value) throw new Error(`先选择 ${spec.label} 项目文件夹`);
    if (!prompt.value.trim()) throw new Error("先写第一条消息");
    const path = workspace.value || "";
    let restore;
    host.disabled = true;
    hostControl.disabled = true;
    try {
      const typed = prompt.value;
      const promptText = short ? short.take() : typed;
      if (!promptText.trim()) throw new Error("先写第一条消息");
      const choice = picker ? picker.choice() : {};
      let r;
      try {
        restore = previewLaunch(form, target, path, promptText);
        r = await callLaunch(link, spec.actions.new, { workspace: path || undefined, prompt: promptText, ...choice });
      } catch (err) {
        if (choice.model && /agent window/i.test(err.message || "")) throw new Error("只有 Cursor 的 agent 窗口能给新对话指定模型：改回「默认」再开，或在电脑上打开 agent 窗口");
        const why = modelRefused(err, choice, target);
        throw why ? new Error(why) : err;
      }
      prompt.value = "";
      short?.clear();
      quiet();
      picker?.reset();
      if (!form.isConnected || cur() !== link || route().name !== "new") return;
      if (r?.conversation) {
        rememberNewChat(link, target, r.conversation, promptText, path);
        nav.go(convHash(target, r.conversation));
      } else {
        toast(r?.needs_confirmation ? "已交给 Cursor：需要在电脑上点确认" : "已新开对话");
      }
    } finally {
      host.disabled = false;
      hostControl.disabled = false;
      restore?.();
      if (form.isConnected && cur() === link && prompt.value && route().name === "new") prompt.focus({ preventScroll: true });
    }
  }); });
  // the send control is quiet while nothing is typed, as in a conversation's composer
  const quiet = () => prompt.parentElement.toggleAttribute("data-empty", !prompt.value.trim());
  prompt.addEventListener("input", () => { quiet(); short?.note(); });
  quiet();
  view().replaceChildren(form);
  workspace.addEventListener("change", async () => {
    const ticket = targetRevision;
    if (workspace.value === "__browse__") {
      workspace.value = chosen;
      const selected = await chooseDirectory(link, chosen);
      if (!workspace.isConnected || ticket !== targetRevision || cur() !== link) return;
      if (selected !== null) {
        if (![...workspace.options].some(o => o.value === selected)) workspace.add(el("option", { value: selected }, baseName(selected)), workspace.options.length - 1);
        workspace.value = selected;
      }
    }
    chosen = workspace.value;
    hint.textContent = displayPath(chosen);
    syncWorkspaceControl(workspace);
  });
  form.addEventListener("tether-ready", () => {
    void picker?.refresh();
    void loadWorkspaces(true);
  });
  async function loadWorkspaces(reconnect = false) {
    const target = host.value, spec = hostOf(target), other = target !== "cursor", ticket = ++request;
    workspace.dataset.loading = "true";
    delete workspace.dataset.loadError;
    if (!reconnect) {
      targetRevision++;
      chosen = "";
      workspace.dataset.emptyHint = target === "claude" ? "选择 Claude Code 项目文件夹" : target === "codex" ? "选择 Codex 项目文件夹" : target === "kiro" ? "选择已在 Kiro 里打开的项目文件夹" : target === "dsh" ? "选择 DSH 会话的工作目录" : "使用电脑上当前打开的工作区";
      workspace.replaceChildren(el("option", { value: "", disabled: other }, other ? `选择 ${spec.label} 项目文件夹` : "当前 Cursor 工作区"),
        el("option", { value: "__browse__" }, "选择其他文件夹…"));
      workspace.value = "";
      hint.textContent = "";
      picker = modelChoice(link, target, "", "new-model-chip");
      short?.mark.remove();
      short = bindShortcode(prompt, picker, link, target, "");
      const nextModels = picker ? picker.chip : el("span");
      models.replaceWith(nextModels);
      if (short) nextModels.after(short.mark);
      models = nextModels;
      void picker?.refresh().then(() => short?.paint());
      syncWorkspaceControl(workspace);
    }
    if (!link?.ready) {
      hint.textContent = displayPath(chosen);
      workspace.dataset.loading = "false";
      return;
    }
    hint.textContent = displayPath(chosen);
    try {
      const recent = await callLaunch(link, spec.actions.list, { limit: 50 });
      if (!workspace.isConnected || ticket !== request || cur() !== link) return;
      const paths = [...new Set((recent || []).map(c => c.workspace).filter(Boolean))];
      for (const path of paths) {
        if (![...workspace.options].some(o => o.value === path)) workspace.add(el("option", { value: path }, baseName(path)), workspace.options.length - 1);
      }
    } catch (error) {
      if (!workspace.isConnected || ticket !== request || cur() !== link) return;
      hint.textContent = other ? error.message + "；仍可选择其他文件夹" : "暂时无法读取最近工作区，可使用当前工作区";
      workspace.dataset.loadError = hint.textContent;
    } finally {
      if (ticket === request) workspace.dataset.loading = "false";
    }
  }
  await loadWorkspaces();
}
function initializeAppearance() {
  delete document.documentElement.dataset.theme;
  try { window.localStorage.removeItem("tether.ui.theme"); } catch { /* Storage may be unavailable. */ }
  const icons = { list: "chat", new: "plus", approvals: "approve", notices: "bell", tools: "sliders" };
  for (const tab of document.querySelectorAll("#tabs a")) {
    const icon = uiIcon(icons[tab.dataset.tab]);
    tab.prepend(["approvals", "notices"].includes(tab.dataset.tab) ? el("span", { class: "tab-icon", "aria-hidden": "true" }, icon) : icon);
  }
  syncCountTab("notices", "通知", noticeTabOn(), 0);
}

// Menu motion and keyed list rendering keep refreshes stable.
let nodeMenuCloseTimer = 0;
let nodeMenuCloseEnd = null;

function cancelNodeMenuClose() {
  clearTimeout(nodeMenuCloseTimer);
  const menu = $("node-menu");
  if (nodeMenuCloseEnd) menu.removeEventListener("animationend", nodeMenuCloseEnd);
  nodeMenuCloseEnd = null;
}

function uiToggleNodeMenu() {
  const menu = $("node-menu");
  if ($("node-switch").getAttribute("aria-expanded") === "true") {
    uiCloseNodeMenu();
    return;
  }
  cancelNodeMenuClose();
  menu.classList.remove("is-closing");
  menu.inert = false;
  menu.removeAttribute("aria-hidden");
  renderNodeMenu();
  menu.hidden = false;
  $("node-switch").setAttribute("aria-expanded", "true");
}

function uiCloseNodeMenu(immediate = false) {
  const menu = $("node-menu");
  const button = $("node-switch");
  button.setAttribute("aria-expanded", "false");
  if (menu.contains(document.activeElement)) button.focus({ preventScroll: true });
  menu.inert = true;
  menu.setAttribute("aria-hidden", "true");
  if (menu.hidden) return;
  if (immediate || motionReduced()) {
    cancelNodeMenuClose();
    menu.hidden = true;
    menu.classList.remove("is-closing");
    return;
  }
  if (menu.classList.contains("is-closing")) return;
  menu.classList.add("is-closing");
  const finish = () => {
    cancelNodeMenuClose();
    menu.hidden = true;
    menu.classList.remove("is-closing");
  };
  nodeMenuCloseEnd = (event) => {
    if (event.target === menu && event.animationName === "menu-lift") finish();
  };
  menu.addEventListener("animationend", nodeMenuCloseEnd);
  // Cleanup also runs if the browser suppresses animation events.
  nodeMenuCloseTimer = setTimeout(finish, 240);
}

function animateNodeChoice() {
  const button = $("node-switch");
  button.classList.remove("is-switching");
  void button.offsetWidth;
  button.classList.add("is-switching");
}

// Display-only state, isolated by computer, host and workspace.
const workspaceFoldKey = "tether.ui.workspace-folds";
const workspaceFolds = new Set();
try {
  const saved = JSON.parse(sessionStorage.getItem(workspaceFoldKey) || "[]");
  if (Array.isArray(saved)) for (const key of saved.slice(-200)) if (typeof key === "string") workspaceFolds.add(key);
} catch { /* Folding still works when storage is unavailable. */ }

function toggleWorkspace(heading) {
  const key = heading.dataset.foldKey;
  const collapsed = !workspaceFolds.has(key);
  if (collapsed) workspaceFolds.add(key); else workspaceFolds.delete(key);
  while (workspaceFolds.size > 200) workspaceFolds.delete(workspaceFolds.values().next().value);
  try { sessionStorage.setItem(workspaceFoldKey, JSON.stringify([...workspaceFolds])); } catch { /* Keep in memory. */ }
  heading.querySelector("button").setAttribute("aria-expanded", String(!collapsed));
  foldWorkspace(heading, collapsed);
}

function paintRowActivity(li, host, activity, source) {
  const doing = activityWords(host, activity, source);
  const meta = li.querySelector(".meta");
  if (doing && !meta) {
    li.querySelector("a.conv").append(activityRow(doing, { tag: "span", cls: "meta", attrs: { "data-live": "" } }));
  } else if (doing) paintActivity(meta, doing);
  else meta?.remove();
}

// uiPaintList draws sections ({host, list}). One host's list passes
// showSoftware false and looks as it did. The active filter passes true:
// a software heading, then that host's workspace groups. Folding a
// workspace stops at the next workspace or the next software heading.
function groupSideChats(rows) {
  const byID = new Map(rows.map(row => [row.id, row]));
  const children = new Map();
  for (const row of rows) {
    const parent = row.parent;
    if (!parent?.id || parent.id === row.id) continue;
    if (!byID.has(parent.id)) byID.set(parent.id, { id: parent.id, title: parent.title, workspace: row.workspace });
    if (!children.has(parent.id)) children.set(parent.id, []);
    children.get(parent.id).push(row);
  }
  const ordered = [];
  const seen = new Set();
  const add = (row, nested) => {
    if (seen.has(row.id)) return;
    seen.add(row.id);
    ordered.push(nested ? { ...row, sideChat: true } : row);
    for (const child of children.get(row.id) || []) add(child, true);
  };
  for (let row of rows) {
    const path = new Set();
    while (byID.has(row.parent?.id) && !path.has(row.id)) {
      path.add(row.id);
      row = byID.get(row.parent.id);
    }
    add(row, false);
  }
  return ordered;
}

function uiPaintList(ul, link, sections, emptyText, showSoftware) {
  if (!ul) return;
  if (deferWorkspacePaint(ul, () => uiPaintList(ul, link, sections, emptyText, showSoftware))) return;
  const preview = ul.classList.contains("list-peer");
  const blocks = [];
  for (const section of sections || []) {
    const rows = section?.list || [];
    if (rows.length && section.host) blocks.push({ host: section.host, list: rows });
  }
  if (!blocks.length) {
    if (emptyText) ul.replaceChildren(el("li", { class: "empty page-empty" }, emptyText));
    return;
  }
  const painted = ul.dataset.listPainted === "1";
  const firstBoxes = painted && !motionReduced() ? measureList(ul) : null;
  const focused = ul.contains(document.activeElement) && document.activeElement.matches(".workspace-toggle") ? document.activeElement : null;
  const existing = new Map([...ul.children].filter((li) => li.dataset.conversation).map((li) => [li.dataset.conversation, li]));
  const headings = new Map([...ul.querySelectorAll(".workspace-group")].map((li) => [li.dataset.group, li]));
  const software = new Map([...ul.querySelectorAll(".software-group")].map((li) => [li.dataset.host, li]));
  const retained = new Set();
  let index = 0;
  const place = (node) => {
    retained.add(node);
    if (ul.children[index] !== node) ul.insertBefore(node, ul.children[index] || null);
    index += 1;
  };
  const nodeId = link?.node?.id || "";
  if (nodeId && !preview) {
    for (const block of blocks) store.primeOpened(localStorage, nodeId, block.host, block.list);
  }
  const snap = nodeId ? store.openedSnap(localStorage, nodeId) : null;
  for (const block of blocks) {
    const host = block.host;
    if (showSoftware) {
      let soft = software.get(host);
      if (!soft) soft = el("li", { class: "software-group", "data-host": host }, el("h2", { class: "software-name" }, hostOf(host).label));
      soft.hidden = false;
      place(soft);
    }
    const groups = new Map();
    for (const c of block.list) {
      const path = c.workspace || "";
      if (!groups.has(path)) groups.set(path, []);
      groups.get(path).push(c);
    }
    // Unassigned conversations follow the named workspaces rather than burying them.
    const orderedGroups = [...groups].sort(([a], [b]) => Number(!a) - Number(!b));
    for (const [path, conversations] of orderedGroups) {
      const groupKey = host + "\0" + path;
      let heading = headings.get(groupKey);
      if (!heading) {
        const label = displayPath(path);
        const parts = label.replace(/\\/g, "/").split("/").filter(Boolean);
        heading = el("li", { class: "workspace-group", "data-workspace": path },
          el("h2", {}, el("button", { type: "button", class: "workspace-toggle", title: label || "未指定工作区", "aria-label": label || "未指定工作区", onclick: () => toggleWorkspace(heading) }, uiIcon("folder"),
            parts.length > 1 ? el("span", { class: "workspace-parent" }, el("span", { class: "workspace-parent-inner" }, parts.slice(0, -1).join(" / ") + " /")) : null,
            el("span", { class: "workspace-name" }, parts.at(-1) || "未指定工作区"), uiIcon("chevron"))));
      }
      heading.dataset.group = groupKey;
      heading.dataset.workspace = path;
      heading.dataset.foldKey = JSON.stringify([link?.node.id || "", host, path]);
      heading.hidden = false;
      const collapsed = workspaceFolds.has(heading.dataset.foldKey);
      heading.querySelector("button").setAttribute("aria-expanded", String(!collapsed));
      place(heading);
      for (const c of host === "codex" ? groupSideChats(conversations) : conversations) {
        if (!preview && link && c.id) {
          const titleKey = convKey(host, c.id);
          const keptTitle = link.titles.get(titleKey);
          if (!(blankTitle(c.title) && keptTitle && !blankTitle(keptTitle))) link.titles.set(titleKey, c.title || "");
        }
        const key = host + "\0" + String(c.id);
        let li = existing.get(key);
        if (!li) {
          li = el("li", { "data-conversation": key }, el("a", { class: "conv", href: convHash(host, c.id) }, el("span", { class: "title" }), el("span", { class: "conv-trailing" }, el("span", { class: "share-mark", hidden: true }, "已分享"), el("span", { class: "badge" }), el("span", { class: "when" }))));
        }
        // one that asks is mid-turn too, and the question is what waits on the person: it keeps its tag
        const asking = c.asking === true;
        const live = !asking && (c.generating || c.status === "generating");
        const primed = snap ? snap.primed[host] : 0;
        const opened = snap ? snap.opened[host + "/" + String(c.id)] : null;
        const dot = nodeId ? store.listDotKind(c, Number(opened?.at) || 0, primed) : "";
        // a conversation that works has its host's running mark before its title, and under the title what it
        // is doing, where the node says (Cursor's wording, as on the live line of its thread)
        const keptRow = link && c.id ? link.titles.get(convKey(host, c.id)) : "";
        const markHost = host === "cursor" && c.source === "molten" ? "cursor-molten" : host;
        li.classList.toggle("side-chat", !!c.sideChat);
        li.querySelector("a.conv").dataset.host = markHost;
        markTitle(li.querySelector(".title"), blankTitle(c.title) && keptRow && !blankTitle(keptRow) ? keptRow : (c.title || "未命名对话"), live, dot, markHost);
        paintRowActivity(li, host, live ? c.activity : null, c.source);
        li.querySelector(".when").textContent = c.updated_at ? shortWhen(c.updated_at) : "";
        li.dataset.updated = String(Number(c.updated_at) || 0);
        li.hidden = collapsed;
        // only what needs a look gets a tag: a finished conversation has none, a working one has its mark
        const badge = li.querySelector(".badge");
        badge.className = `badge${asking ? " ask" : c.status === "aborted" ? " bad" : ""}`;
        badge.textContent = asking ? "等你回答" : c.status === "aborted" ? "中止" : c.status && !["completed", "none", "generating"].includes(c.status) ? c.status : "";
        badge.hidden = !badge.textContent;
        const shared = (link?.shares || []).some((s) => s.conversation === c.id && (!s.host || s.host === host));
        const sm = li.querySelector(".share-mark");
        if (sm) sm.hidden = !shared;
        place(li);
      }
    }
  }
  const leaving = [];
  for (const li of [...ul.children]) {
    if (retained.has(li)) continue;
    if (firstBoxes) leaving.push(li);
    else li.remove();
  }
  flipList(ul, firstBoxes, leaving);
  ul.dataset.listPainted = "1";
  if (link?.attention.size && view()?.dataset.page === "approvals") renderAttention();
  // Moving a keyed heading with insertBefore can blur its native button.
  if (focused?.isConnected && document.activeElement !== focused) focused.focus({ preventScroll: true });
}

function initializeNodeMotion() {
  const menu = $("node-menu");
  const button = $("node-switch");
  // Keep the popup in the header and next in tab order, before the UI switch.
  button.after(menu);
  document.addEventListener("pointerdown", (event) => {
    if (!menu.hidden && !menu.contains(event.target) && !button.contains(event.target)) uiCloseNodeMenu();
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && button.getAttribute("aria-expanded") === "true") {
      event.preventDefault();
      uiCloseNodeMenu();
      button.focus({ preventScroll: true });
    }
  });
  document.addEventListener("focusin", (event) => {
    if (!menu.hidden && !menu.contains(event.target) && !button.contains(event.target)) uiCloseNodeMenu();
  });
  button.addEventListener("animationend", (event) => {
    if (event.animationName === "surface-arrive") button.classList.remove("is-switching");
  });
}

initializeNodeMotion();

// data-scrolling on the root while anything scrolls, until it has been still
// for a moment (style.css holds the running animations meanwhile).
{
  let still = 0;
  const root = document.documentElement;
  document.addEventListener("scroll", () => {
    if (!still) root.dataset.scrolling = "";
    clearTimeout(still);
    still = setTimeout(() => {
      still = 0;
      delete root.dataset.scrolling;
    }, 160);
  }, { capture: true, passive: true });
}

// Motion preference is a local display setting, independent of pairing data.
const motionStorageKey = "tether.ui.motion";
const motionSystem = window.matchMedia("(prefers-reduced-motion: reduce)");
let motionPreference = null;
try {
  const saved = window.localStorage.getItem(motionStorageKey);
  if (saved === "reduce" || saved === "full") motionPreference = saved;
} catch { /* Keep the preference in memory when browser storage is unavailable. */ }

function motionReduced() {
  return document.documentElement.dataset.motion === "reduce";
}

function applyMotionPreference() {
  document.documentElement.dataset.motion = motionPreference || (motionSystem.matches ? "reduce" : "full");
  const control = $("reduce-motion");
  if (control) {
    control.setAttribute("aria-checked", String(motionReduced()));
  }
  if (motionReduced()) {
    stopListMotion($("conv-list"));
    for (const face of document.querySelectorAll(".selection-glide")) cancelAnims(face);
    document.querySelectorAll(".motion-enter,.motion-item,.motion-reorder-up,.motion-reorder-down,.motion-feedback,.motion-status,.motion-list-switch").forEach(element => {
      element.classList.remove("motion-enter", "motion-item", "motion-reorder-up", "motion-reorder-down", "motion-feedback", "motion-status", "motion-list-switch");
      delete element.dataset.direction;
    });
    if ($("node-menu").classList.contains("is-closing")) uiCloseNodeMenu(true);
    if ($("toast").classList.contains("is-leaving")) finishMotionToast();
  }
}

function motionSetting() {
  const control = el("button", { id: "reduce-motion", class: "motion-toggle", type: "button", role: "switch", "aria-checked": String(motionReduced()), "aria-labelledby": "motion-setting-label" }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  control.addEventListener("click", () => {
    motionPreference = motionReduced() ? "full" : "reduce";
    try { window.localStorage.setItem(motionStorageKey, motionPreference); } catch { /* The control still applies for this page. */ }
    applyMotionPreference();
    if (!motionReduced()) motionOnce(control.closest("section"), "motion-feedback");
  });
  const approvalsOn = approvalsPageOn();
  const approvals = el("button", { id: "approvals-page", class: "motion-toggle", type: "button", role: "switch", "aria-checked": String(approvalsOn), "aria-labelledby": "approvals-setting-label" }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  approvals.addEventListener("click", () => {
    approvalsPreference = approvalsPageOn() ? "off" : "on";
    try { window.localStorage.setItem(approvalsStorageKey, approvalsPreference); } catch { /* The control still applies for this page. */ }
    const going = approvalsPageOn() ? "#/approvals" : route().name === "approvals" ? "#/" : "";
    if (!going || !nav.go(going)) render();
  });
  return el("section", { class: "motion-settings", "aria-labelledby": "motion-settings-title" },
    el("h2", { id: "motion-settings-title" }, "界面设置"),
    appearanceSetting(),
    settingRow("motion-setting-label", "减少动态效果", control),
    settingRow("approvals-setting-label", "单独的审批页", approvals),
    settingRow("suggestions-setting-label", "AI 回复建议", suggestionSwitch("suggestions-setting")),
    noticeTabSetting(),
    recentSetting(),
    imageSetting(),
    attachSetting(),
    settingRow("diagnostics-label", "PWA 诊断", el("button", { id: "open-diagnostics", class: "btn small", type: "button", onclick: () => diagnostics ? diagnostics.show() : toast("诊断组件未加载，请重新打开页面") }, "查看日志")));
}

function appearanceSetting() {
  const control = el("fieldset", { id: "appearance", class: "host-segments" });
  const current = document.documentElement.dataset.appearance || "system";
  for (const [value, label, icon] of [["system", "自动（跟随系统）", "monitor"], ["light", "日间", "sun"], ["dark", "夜间", "moon"]]) {
    const radio = el("input", { type: "radio", name: "appearance", value, "aria-label": label });
    radio.checked = value === current;
    control.append(el("label", { class: "host-segment", title: label }, radio, el("span", {}, uiIcon(icon))));
  }
  control.addEventListener("change", (event) => {
    document.dispatchEvent(new CustomEvent("tether-appearance-request", { detail: event.target.value }));
  });
  return settingRow("appearance-label", "外观", control);
}

document.addEventListener("tether-appearance-changed", () => {
  for (const radio of document.querySelectorAll("#appearance input")) {
    radio.checked = radio.value === document.documentElement.dataset.appearance;
  }
});

function noticeTabSetting() {
  const control = el("button", { id: "notice-tab", class: "motion-toggle", type: "button", role: "switch", "aria-checked": String(noticeTabOn()), "aria-labelledby": "notice-tab-setting-label" }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  control.addEventListener("click", () => {
    noticeTabPreference = noticeTabOn() ? "off" : "on";
    try { window.localStorage.setItem(noticeTabKey, noticeTabPreference); } catch { /* The control still applies for this page. */ }
    control.setAttribute("aria-checked", String(noticeTabOn()));
    paintNotices();
  });
  return settingRow("notice-tab-setting-label", "单独的通知列表", control);
}

function settingChoice(id, title, value, advance) {
  const current = el("span", {}, value);
  const control = el("button", {
    id, class: "btn small setting-control", type: "button", "aria-labelledby": `${id}-label ${id}`,
    onclick: () => { current.textContent = advance(); },
  }, current);
  return settingRow(id + "-label", title, control);
}

function attachSetting() {
  return settingChoice("attach-warn", "大图上传确认阈值", `${warnMB()} MB`, () => `${nextWarnMB()} MB`);
}

function imageSetting() {
  return settingChoice("image-auto", "自动加载回复图片的上限", autoText(autoMax()), () => autoText(nextAutoMax()));
}

function recentSetting() {
  return settingChoice("recent-hours", "最近列表", `${recentHours()}小时`, () => {
    const hours = nextRecentHours();
    if (listHost === "active" && $("conv-list")) renderList();
    return `${hours}小时`;
  });
}

function motionOnce(element, name = "motion-enter") {
  if (!element || motionReduced()) return;
  element.classList.add(name);
}
document.addEventListener("animationend", event => {
  if (!(event.target instanceof Element)) return;
  if (event.animationName === "list-switch-enter") {
    event.target.classList.remove("motion-list-switch");
    delete event.target.dataset.direction;
  }
  if (event.animationName === "surface-arrive" || event.animationName === "surface-rise") event.target.classList.remove("motion-enter", "motion-item", "motion-reorder-up", "motion-reorder-down", "motion-feedback", "motion-status");
});

// still: the view is a list that stood all along, or it is being shown by nav.js's own move: nothing fades in.
function animateRoute(still = false) {
  const host = view();
  // Animate content, leaving the scrolling shell and fixed controls in place.
  const selector = ":scope > .head,:scope > h1,:scope > section,:scope > .settings-tabs,:scope > .tools-group:not([hidden]),:scope > form,:scope > .fingerprint,:scope > #key-note,:scope > .composer";
  if (!still) for (const element of host.querySelectorAll(selector)) motionOnce(element);
  const active = document.querySelector("#tabs a[aria-current=page]");
  $("tabs").dataset.activeTab = active?.dataset.tab || "list";
}

let attentionMotionKeys = new Set();
function animateAttention() {
  const next = new Set();
  const node = cur()?.node.id || "";
  const stacked = $("attention").dataset.deck === "stack";
  for (const card of $("attention").querySelectorAll(".card")) {
    const key = node + ":" + card.dataset.motionKey;
    next.add(key);
    if (!stacked && !attentionMotionKeys.has(key)) motionOnce(card, "motion-item");
  }
  attentionMotionKeys = next;
}

function queueMotionSnapshot(box) {
  return new Map([...(box?.querySelectorAll("li[data-queue-key]") || [])].map((row, index) => [row.dataset.queueKey, index]));
}
function animateQueue(box, previous) {
  if (!box || box.hidden) return;
  [...box.querySelectorAll("li[data-queue-key]")].forEach((row, index) => {
    const old = previous.get(row.dataset.queueKey);
    if (old === undefined) motionOnce(row, "motion-item");
    else if (old !== index) motionOnce(row, old > index ? "motion-reorder-up" : "motion-reorder-down");
  });
}

function animateBubbles(thread, bubbles) {
  if (!thread || !bubbles?.length) return;
  [...thread.querySelectorAll(".bubble, .host-notice")].slice(-Math.min(bubbles.length, 3)).forEach(bubble => motionOnce(bubble, "motion-item"));
}

let toastExitTimer = 0;
function finishMotionToast() {
  toastOwner = null;
  clearTimeout(toastExitTimer);
  const element = $("toast");
  element.hidden = true;
  element.classList.remove("is-leaving", "motion-toast-in");
}
function showMotionToast() {
  clearTimeout(toastExitTimer);
  const element = $("toast");
  element.classList.remove("is-leaving", "motion-toast-in");
  if (!motionReduced()) {
    void element.offsetWidth;
    element.classList.add("motion-toast-in");
  }
}
function hideMotionToast() {
  if (motionReduced()) { finishMotionToast(); return; }
  $("toast").classList.remove("motion-toast-in");
  $("toast").classList.add("is-leaving");
  toastExitTimer = setTimeout(finishMotionToast, 140);
}

applyMotionPreference();
motionSystem.addEventListener("change", () => { if (!motionPreference) applyMotionPreference(); });
window.addEventListener("storage", event => {
  if (event.key !== motionStorageKey && event.key !== null) return;
  motionPreference = event.newValue === "full" || event.newValue === "reduce" ? event.newValue : null;
  applyMotionPreference();
});
// Workspace choice uses the existing select as its value and option source.
function syncWorkspaceControl(select) {
  const trigger = select.parentElement?.querySelector(".workspace-trigger");
  if (!trigger) return;
  const option = select.selectedOptions[0];
  trigger.querySelector(".workspace-value").textContent = option?.textContent || "当前 Cursor 工作区";
  trigger.title = select.value && select.value !== "__browse__" ? displayPath(select.value) : select.dataset.emptyHint || "使用电脑上当前打开的工作区";
}

function workspaceControl(select) {
  select.hidden = true;
  select.tabIndex = -1;
  select.setAttribute("aria-hidden", "true");
  const trigger = el("button", { id: "workspace-trigger", class: "workspace-trigger", type: "button", "aria-haspopup": "dialog", "aria-expanded": "false", "aria-controls": "workspace-dialog", "aria-labelledby": "workspace-label workspace-value" },
    uiIcon("folder"), el("span", { id: "workspace-value", class: "workspace-value" }, "当前 Cursor 工作区"), uiIcon("chevron"));
  const wrapper = el("div", { class: "workspace-control" }, select, trigger);
  trigger.addEventListener("click", async () => {
    if (trigger.getAttribute("aria-expanded") === "true") {
      const menu = document.getElementById("workspace-dialog");
      if (menu?.open) closeLocalDialog(menu, "cancel");
      return;
    }
    const value = await chooseWorkspace(select, trigger);
    if (value === null || !select.isConnected) return;
    select.value = value;
    select.dispatchEvent(new Event("change", { bubbles: true }));
    syncWorkspaceControl(select);
  });
  return wrapper;
}

function chooseWorkspace(select, trigger) {
  if (document.querySelector("dialog[open]")) return Promise.resolve(null);
  const close = iconButton(el("button", { class: "btn small", type: "button" }), "close", "关闭工作区选择");
  const choices = el("div", { class: "workspace-choices", role: "listbox", "aria-label": "工作区" });
  const message = el("p", { class: "hint workspace-load-state", role: "status" });
  const browse = el("button", { class: "btn workspace-browse", type: "button" }, uiIcon("folder"), "选择其他文件夹…");
  const dialog = el("dialog", { id: "workspace-dialog", class: "local-dialog workspace-dialog", "aria-labelledby": "workspace-dialog-title" },
    el("div", { class: "workspace-dialog-head" }, el("div", {}, el("h2", { id: "workspace-dialog-title" }, "选择工作区"), el("p", { class: "hint" }, cur()?.node.name || "电脑")), close), choices, message, browse);
  let chosen = null;
  const selectValue = value => {
    if (dialog.dataset.closing) return;
    chosen = value;
    closeLocalDialog(dialog, "select");
  };
  const paint = () => {
    if (dialog.dataset.closing) return;
    const focused = choices.contains(document.activeElement) ? document.activeElement.dataset.value : null;
    const options = [...select.options].filter(option => option.value !== "__browse__");
    choices.replaceChildren(...options.map(option => el("button", {
      type: "button", class: "workspace-option", title: displayPath(option.value) || option.textContent, role: "option", "aria-selected": String(option.value === select.value),
      tabindex: option.value === select.value ? 0 : -1, "data-value": option.value, disabled: option.disabled, onclick: () => selectValue(option.value),
    }, uiIcon("folder"), el("span", { class: "workspace-option-copy" }, el("span", { class: "workspace-option-name" }, option.textContent),
      el("span", { class: "workspace-option-path" }, option.value ? el("bdi", { dir: "ltr" }, displayPath(option.value)) : select.dataset.emptyHint || "使用电脑上当前打开的工作区")), el("span", { class: "workspace-check", "aria-hidden": "true" }))));
    browse.hidden = ![...select.options].some(option => option.value === "__browse__");
    message.textContent = select.dataset.loading === "true" ? "正在读取最近工作区…" : select.dataset.loadError || "";
    message.hidden = !message.textContent;
    const enabled = [...choices.querySelectorAll("button:enabled")];
    const active = enabled.find(button => button.dataset.value === focused) || enabled.find(button => button.getAttribute("aria-selected") === "true") || enabled[0];
    for (const button of enabled) button.tabIndex = button === active ? 0 : -1;
    if (focused !== null) active?.focus({ preventScroll: true });
  };
  choices.addEventListener("keydown", event => {
    const options = [...choices.querySelectorAll("button:not(:disabled)")];
    const index = options.indexOf(document.activeElement);
    let next;
    if (event.key === "ArrowDown") next = (index + 1) % options.length;
    else if (event.key === "ArrowUp") next = (index - 1 + options.length) % options.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = options.length - 1;
    else return;
    event.preventDefault();
    options.forEach((option, i) => { option.tabIndex = i === next ? 0 : -1; });
    options[next]?.focus({ preventScroll: true });
    options[next]?.scrollIntoView({ block: "nearest", behavior: "instant" });
  });
  close.addEventListener("click", () => closeLocalDialog(dialog, "cancel"));
  browse.addEventListener("click", () => selectValue("__browse__"));
  dialog.addEventListener("cancel", event => { event.preventDefault(); closeLocalDialog(dialog, "cancel"); });
  dialog.addEventListener("click", event => {
    if (event.target !== dialog) return;
    const rect = dialog.getBoundingClientRect();
    if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) closeLocalDialog(dialog, "cancel");
  });
  const desktop = desktopLayout.matches;
  const lifetime = new AbortController();
  const { signal } = lifetime;
  let returnFocus = true;
  const dismiss = () => closeLocalDialog(dialog, "cancel");
  const place = () => {
    if (!trigger.isConnected || desktop !== desktopLayout.matches) return dismiss();
    if (!desktop) return;
    const r = trigger.getBoundingClientRect();
    const below = innerHeight - r.bottom - 12;
    const above = r.top - 12;
    const up = below < 220 && above > below;
    if (r.bottom <= 0 || r.top >= innerHeight || !r.width) return dismiss();
    const width = Math.min(Math.max(r.width, 320), innerWidth - 24);
    dialog.style.width = `${width}px`;
    dialog.style.left = `${Math.max(12, Math.min(r.left, innerWidth - width - 12))}px`;
    dialog.style.top = up ? "auto" : `${r.bottom + 4}px`;
    dialog.style.bottom = up ? `${innerHeight - r.top + 4}px` : "auto";
    dialog.style.maxHeight = `${Math.min(356, Math.max(0, up ? above : below))}px`;
  };
  window.addEventListener("hashchange", dismiss, { signal });
  desktopLayout.addEventListener("change", dismiss, { signal });
  const size = new ResizeObserver(place);
  if (desktop) {
    dialog.classList.add("workspace-dropdown");
    dialog.querySelector(".workspace-dialog-head").hidden = true;
    size.observe(trigger);
    window.addEventListener("resize", place, { signal });
    window.addEventListener("scroll", event => {
      if (!dialog.contains(event.target)) place();
    }, { capture: true, signal });
    const outside = event => {
      if (dialog.contains(event.target) || trigger.contains(event.target) || dialog.dataset.closing) return;
      returnFocus = false;
      dismiss();
    };
    document.addEventListener("pointerdown", outside, { capture: true, signal });
    document.addEventListener("focusin", outside, { signal });
    dialog.addEventListener("keydown", event => {
      if (event.key !== "Escape") return;
      event.preventDefault();
      dismiss();
    });
  }
  const observer = new MutationObserver(paint);
  observer.observe(select, { childList: true, attributes: true, attributeFilter: ["data-loading", "data-load-error"] });
  const result = new Promise(resolve => dialog.addEventListener("close", () => {
    observer.disconnect();
    size.disconnect();
    lifetime.abort();
    dialog.remove();
    trigger.setAttribute("aria-expanded", "false");
    if (returnFocus && trigger.isConnected && route().name === "new") trigger.focus({ preventScroll: true });
    resolve(dialog.returnValue === "select" ? chosen : null);
  }, { once: true }));
  paint();
  document.body.append(dialog);
  trigger.setAttribute("aria-expanded", "true");
  if (desktop) {
    place();
    dialog.show();
  } else dialog.showModal();
  const first = choices.querySelector("[aria-selected=true]:enabled") || choices.querySelector(":enabled") || browse;
  first.tabIndex = 0;
  first.focus({ preventScroll: true });
  first.scrollIntoView({ block: "nearest", behavior: "instant" });
  return result;
}

initializeAppearance();
boot().catch(() => {
  bootState = "boot-failed";
  diagnostics?.record("boot-failed");
  console.error("[PWA] boot failed");
});
