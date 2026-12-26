// Runs web/app/store.js cache helpers on a memory storage and prints the
// result. Argument: store.js.
import { pathToFileURL } from "node:url";
import assert from "node:assert/strict";

const store = await import(pathToFileURL(process.argv[2]).href);
const node = "dev_" + "A".repeat(24);
const other = "dev_" + "B".repeat(24);

{
  const cache = memory();
  const receipt = { text: "synthetic pending message", after: 12, status: "uncertain", queueId: "receipt", nativeQueue: true, extra: "drop" };
  store.putThread(cache, node, "pending", { bubbles: [], receipts: [receipt, { ...receipt, text: "x".repeat(store.MAX_DRAFT + 1) }, { ...receipt, status: "invalid" }] }, "codex");
  assert.deepEqual(store.threadOf(cache, node, "pending", "codex").receipts, [{ text: receipt.text, after: 12, status: "uncertain", queueId: "receipt", nativeQueue: true }]);
  assert.equal(store.threadOf(cache, other, "pending", "codex"), null);
  assert.equal(store.threadOf(cache, node, "pending", "cursor"), null);
  store.putThread(cache, node, "pending", { bubbles: [], receipts: [] }, "codex");
  assert.deepEqual(store.threadOf(cache, node, "pending", "codex").receipts, []);
}

function memory(items) {
  const m = new Map(Object.entries(items ?? {}));
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => m.set(k, String(v)),
    removeItem: (k) => m.delete(k),
    snapshot: () => Object.fromEntries(m),
  };
}

// Only Cursor Molten reports these phases, even when ids coincide.
for (const kind of ["replying", "summarizing"]) {
  const cache = memory();
  const item = { id: "same", source: "molten", generating: true, activity: { kind, extra: "drop" } };
  store.putList(cache, node, [item, { ...item, id: "other", source: "glass" }]);
  store.putList(cache, node, [item], "codex");
  assert.deepEqual(store.listOf(cache, node).map((row) => row.activity), [{ kind }, undefined]);
  assert.equal(store.listOf(cache, node, "codex")[0].activity, undefined);
}

const s = memory();
const items = Array.from({ length: 52 }, (_, i) => ({
  id: "c-" + i,
  title: "t" + i,
  workspace: "/w",
  updated_at: 1000 + i,
  status: "completed",
  generating: false,
  extra: "drop me",
}));
store.putList(s, node, items);
store.putList(s, "not-an-id", items);
const list = store.listOf(s, node);
store.putThread(s, node, "c-1", {
  title: "alpha",
  bubbles: [
    { role: "user", text: "hi", created_at: 1, secret: "no" },
    { role: "assistant", text: "yo", created_at: 2, truncated: true },
    { role: "tool", created_at: 3, tool: { name: "t", summary: "s", status: "completed" } },
  ],
  lastRow: 3,
  nextBefore: 0,
});
for (let i = 0; i < 22; i++) store.putThread(s, node, "c-old-" + i, { title: "x", bubbles: [], lastRow: i, nextBefore: 0 });
store.putThread(s, node, "c-1", { title: "alpha-again", bubbles: [{ role: "user", text: "later", created_at: 9 }], lastRow: 9, nextBefore: 1, updatedAt: 1700000000 });
const thread = store.threadOf(s, node, "c-1");
store.flush(s); // writes are held for a moment; the raw storage is read below
const kept = Object.keys(JSON.parse(s.getItem(store.CACHE))[node].threads);
store.dropNodeCache(s, node);
const afterDrop = { list: store.listOf(s, node), thread: store.threadOf(s, node, "c-1"), cache: s.getItem(store.CACHE), v2: s.getItem(store.STORE) };
store.putList(s, other, [{ id: "c-z", title: "z", updated_at: 1 }]);
store.clear(s);

// What the page shows while the node is away: the rows that wait on an
// answer, when a list and a thread were last in step, a thread's running
// turn and queue, and the node's last cursor.status.
const away = {};
{
  const a = memory();
  store.putList(a, node, [
    { id: "c-ask", title: "asks", updated_at: 3, status: "generating", generating: true, asking: true },
    { id: "c-not", title: "truthy is not true", updated_at: 2, asking: "yes" },
    { id: "c-plain", title: "plain", updated_at: 1 },
  ], "cursor", 5000);
  const rows = store.listOf(a, node);
  away.asking = rows.map((r) => r.asking === true);
  away.askingKeys = rows.map((r) => Object.prototype.hasOwnProperty.call(r, "asking"));
  away.listAt = store.listAtOf(a, node);
  store.touchList(a, node, 6000);
  away.listAtTouched = store.listAtOf(a, node);
  store.touchList(a, node, 5500); // an older time does not move it back
  away.listAtNotBack = store.listAtOf(a, node);
  store.touchList(a, node, 9000, "kiro"); // a list never kept has no time
  away.listAtNeverKept = store.listAtOf(a, node, "kiro");
  store.flush(a);
  away.kiroSectionMade = !!JSON.parse(a.getItem(store.CACHE))[node].hosts;
  store.putList(a, node, [{ id: "sess_1", title: "k", updated_at: 1 }], "kiro", 7000);
  away.listAtPerHost = [store.listAtOf(a, node), store.listAtOf(a, node, "kiro"), store.listAtOf(a, node, "codex"), store.listAtOf(a, other)];

  const long = "p".repeat(500);
  store.putThread(a, node, "c-ask", {
    title: "asks",
    bubbles: [{ role: "user", text: "hi", created_at: 1 }],
    lastRow: 1,
    nextBefore: 0,
    updatedAt: 3,
    generating: true,
    syncedAt: 7000,
    queue: { count: 25, items: Array.from({ length: 25 }, (_, i) => ({ id: "q" + i, item_id: "q" + i, preview: long, model: i === 0 ? "gpt-x" : "", text: "the whole message", secret: "no" })) },
  });
  const t = store.threadOf(a, node, "c-ask");
  away.thread = { generating: t.generating, syncedAt: t.syncedAt, queueCount: t.queue.count, queueItems: t.queue.items.length, previewLen: t.queue.items[0].preview.length, itemKeys: Object.keys(t.queue.items[0]).sort(), firstModel: t.queue.items[0].model, firstId: t.queue.items[0].id };
  store.putThread(a, node, "c-plain", { title: "plain", bubbles: [], lastRow: 0, nextBefore: 0, generating: false, queue: { count: 0, items: [] }, syncedAt: "soon" });
  away.plainKeys = Object.keys(store.threadOf(a, node, "c-plain")).sort();

  store.putStatus(a, node, { running: true, bridge_connected: false, generating: 1, version: "3.23.12", pid: 4242, token: "no", adapter: { version: "3.23.12", patched: true, verified: false, path: "/secret/install" } }, 8000);
  away.status = store.statusOf(a, node);
  away.statusOther = store.statusOf(a, other);
  store.putStatus(a, node, "not a status", 9000);
  away.statusKeptAt = store.statusOf(a, node).at;
  // the other sections are still there after a status was written
  away.afterStatus = [store.listOf(a, node).length, store.listOf(a, node, "kiro").length, store.threadOf(a, node, "c-ask") !== null];
}

// What a list row was doing, and the node's counts of each host's
// conversations kept with its status: clipped, and only what is well-formed.
const doing = {};
{
  const d = memory();
  store.putList(d, node, [
    { id: "x-tool", title: "t", updated_at: 4, generating: true, activity: { kind: "tool", name: "n".repeat(100), summary: "s".repeat(500), extra: "no" } },
    { id: "x-think", title: "t", updated_at: 3, generating: true, activity: { kind: "thinking", name: "no" } },
    { id: "x-odd", title: "t", updated_at: 2, generating: true, activity: { kind: "something-new" } },
    { id: "x-none", title: "t", updated_at: 1 },
  ], "codex", 5000);
  doing.rows = store.listOf(d, node, "codex").map((r) => r.activity ?? null);
  store.putStatus(d, node, { running: true, hosts: { codex: { generating: 2, asking: 0 }, kiro: { generating: 0, asking: 1 }, bogus: { generating: 9 }, dsh: "x", cursor: { generating: -1, asking: 1.5 } } }, 6000);
  doing.hosts = store.statusOf(d, node).hosts;
  store.putStatus(d, node, { running: true, hosts: null }, 7000);
  doing.noHosts = Object.hasOwn(store.statusOf(d, node), "hosts");
  doing.junk = [store.hostsOf(null), store.hostsOf([]), store.hostsOf("x")];
  const kept = memory({ [store.CACHE]: JSON.stringify({ [node]: { status: { at: 1, running: true, hosts: "junk" } } }) });
  doing.keptJunk = Object.hasOwn(store.statusOf(kept, node), "hosts");
}

// The queue of a Codex, Kiro or DSH thread: in that host's section, with
// Cursor's caps, apart from Cursor's queue of the same id.
const hostQueue = {};
{
  const h = memory();
  const long = "p".repeat(500);
  const queue = (n, tag) => ({ count: n, items: Array.from({ length: n }, (_, i) => ({ id: tag + i, preview: long, model: i === 0 ? "gpt-x" : "", text: "the whole message" })) });
  for (const host of ["codex", "kiro", "dsh"]) store.putThread(h, node, "same-id", { title: host, bubbles: [], lastRow: 1, nextBefore: 0, queue: queue(25, host + "-q") }, host);
  store.putThread(h, node, "same-id", { title: "cursor", bubbles: [], lastRow: 1, nextBefore: 0, queue: queue(2, "cursor-q") });
  store.flush(h);
  const raw = JSON.parse(h.getItem(store.CACHE))[node];
  const shape = (q) => (q ? [q.count, q.items.length, q.items[0].id, q.items[0].preview.length, q.items[0].model, Object.keys(q.items[0]).sort().join()].join("|") : null);
  hostQueue.hosts = ["codex", "kiro", "dsh"].map((host) => shape(raw.hosts?.[host]?.threads?.["same-id"]?.queue));
  hostQueue.cursor = shape(raw.threads?.["same-id"]?.queue);
  hostQueue.read = store.threadOf(h, node, "same-id", "dsh")?.queue?.items?.[1]?.id ?? null;
}

// A cache written before any of that: it reads as "not known", and is
// written to like any other.
const old = {};
{
  const legacy = { [node]: { list: [{ id: "c-old", title: "old", workspace: "/w", updated_at: 5, status: "completed", generating: true }], threads: { "c-old": { title: "old", bubbles: [{ role: "user", text: "hi", created_at: 1 }], lastRow: 1, nextBefore: 0, updatedAt: 3 } }, hosts: { kiro: { list: [], threads: {} } } } };
  const o = memory({ [store.CACHE]: JSON.stringify(legacy) });
  let threw = false;
  try {
    const t = store.threadOf(o, node, "c-old");
    old.read = { listAt: store.listAtOf(o, node), kiroListAt: store.listAtOf(o, node, "kiro"), status: store.statusOf(o, node), asking: store.listOf(o, node)[0].asking === true, generating: t.generating === true, queue: t.queue ?? null, syncedAt: t.syncedAt ?? 0, bubbles: t.bubbles.length };
    store.touchList(o, node, 4000);
    store.putThread(o, node, "c-new", { title: "new", bubbles: [], lastRow: 0, nextBefore: 0, syncedAt: 4000 });
    store.putStatus(o, node, { running: false }, 4000);
    old.after = { oldThread: store.threadOf(o, node, "c-old")?.title ?? null, newSyncedAt: store.threadOf(o, node, "c-new").syncedAt, listAt: store.listAtOf(o, node), statusAt: store.statusOf(o, node).at, rows: store.listOf(o, node).length };
  } catch (e) {
    threw = String(e);
  }
  old.threw = threw;
}

// A write is held: read back at once, in storage after flush (or the
// moment), and a device forgotten meanwhile leaves nothing behind.
const held = {};
{
  const w = memory();
  store.putList(w, node, [{ id: "c-h", title: "held", updated_at: 1 }]);
  held.readBeforeFlush = store.listOf(w, node).map((c) => c.id);
  held.storedBeforeFlush = w.getItem(store.CACHE);
  store.flush(w);
  held.storedAfterFlush = JSON.parse(w.getItem(store.CACHE))[node].list.map((c) => c.id);
  w.setItem(store.CACHE, JSON.stringify({ [node]: { list: [{ id: "c-other-tab", title: "x", updated_at: 2 }], threads: {} } }));
  held.readAfterOtherWrite = store.listOf(w, node).map((c) => c.id);
  const c = memory();
  store.putList(c, node, [{ id: "c-gone", title: "gone", updated_at: 1 }]);
  store.clear(c);
  await new Promise((r) => setTimeout(r, 300));
  held.afterClearAndWait = c.snapshot();
}

// Drafts: one per node, host and conversation, bounded, dropped with the
// node and with the device.
const drafts = {};
{
  const d = memory();
  store.putDraft(d, node, "c-1", "cursor draft", "cursor", 10);
  store.putDraft(d, node, "c-1", "codex draft", "codex", 11);
  store.putDraft(d, other, "c-1", "other node draft", "cursor", 12);
  store.putDraft(d, "not-an-id", "c-1", "nowhere", "cursor", 13);
  store.putDraft(d, node, "c-1", "bad host", "vscode", 14);
  drafts.apart = [store.draftOf(d, node, "c-1"), store.draftOf(d, node, "c-1", "codex"), store.draftOf(d, other, "c-1"), store.draftOf(d, node, "c-1", "kiro"), store.draftOf(d, "not-an-id", "c-1"), store.draftOf(d, node, "c-1", "vscode")];
  store.putDraft(d, node, "c-1", "   ", "cursor", 15); // nothing typed: gone
  drafts.emptied = store.draftOf(d, node, "c-1");
  store.putDraft(d, node, "c-2", "short", "cursor", 16);
  store.putDraft(d, node, "c-2", "x".repeat(store.MAX_DRAFT + 1), "cursor", 17); // too long to keep: not cut, and the older text goes
  drafts.tooLong = store.draftOf(d, node, "c-2");
  store.putDraft(d, node, "c-3", "x".repeat(store.MAX_DRAFT), "cursor", 18);
  drafts.atLimit = store.draftOf(d, node, "c-3").length;
  for (let i = 0; i < store.MAX_DRAFTS + 5; i++) store.putDraft(d, node, "many-" + i, "draft " + i, "kiro", 100 + i);
  const raw = JSON.parse(d.getItem(store.DRAFTS));
  drafts.count = Object.values(raw).reduce((n, of) => n + Object.keys(of).length, 0);
  drafts.newestKept = store.draftOf(d, node, "many-" + (store.MAX_DRAFTS + 4), "kiro");
  drafts.oldestGone = store.draftOf(d, node, "c-1", "codex") === "" && store.draftOf(d, other, "c-1") === "";
  store.putDraft(d, other, "c-9", "other again", "cursor", 999);
  store.dropNodeCache(d, node);
  drafts.afterDrop = [store.draftOf(d, node, "many-" + (store.MAX_DRAFTS + 4), "kiro"), store.draftOf(d, other, "c-9")];
  store.dropNodeCache(d, other);
  drafts.keyGoneWhenEmpty = d.getItem(store.DRAFTS);
  store.putDraft(d, node, "c-1", "before clear", "cursor", 1);
  store.clear(d);
  drafts.afterClear = d.snapshot();
  // a storage that takes nothing loses the draft and does not throw
  const none = memory();
  none.setItem = () => {
    throw new Error("QuotaExceededError");
  };
  let threw = false;
  try {
    store.putDraft(none, node, "c-1", "lost", "cursor", 1);
  } catch {
    threw = true;
  }
  drafts.fullThrew = threw;
  // a damaged entry reads as no draft
  const bad = memory({ [store.DRAFTS]: JSON.stringify({ [node]: { "cursor/c-1": { text: 7 }, "cursor/c-2": "x" }, junk: 3 }) });
  drafts.damaged = [store.draftOf(bad, node, "c-1"), store.draftOf(bad, node, "c-2")];
  store.putDraft(bad, node, "c-3", "fine", "cursor", 2);
  drafts.damagedThenWritten = store.draftOf(bad, node, "c-3");
}

// Opened: first list of a host is seen; a later finish is unread until opened;
// cap 200; dropped with the node and the device.
const opened = {};
{
  const o = memory();
  store.putList(o, node, [
    { id: "c-done", title: "done", updated_at: 10, status: "completed" },
    { id: "c-run", title: "run", updated_at: 11, status: "generating", generating: true },
    { id: "c-ask", title: "ask", updated_at: 12, status: "completed", asking: true },
  ], "cursor", 100);
  opened.firstPrimed = store.hostPrimed(o, node, "cursor");
  opened.firstOpenedCount = Object.keys(JSON.parse(o.getItem(store.OPENED))[node].opened || {}).length;
  opened.firstKinds = store.listOf(o, node).map((row) => store.listDotKind(row, store.openedAt(o, node, row.id, "cursor"), store.primedAt(o, node, "cursor")));
  opened.unprimedKind = store.listDotKind({ id: "c-done", updated_at: 10, status: "completed" }, 0, 0);
  store.putList(o, node, [
    { id: "c-done", title: "done", updated_at: 20, status: "completed" },
    { id: "c-new", title: "new", updated_at: 21, status: "completed" },
    { id: "c-err", title: "err", updated_at: 22, status: "error" },
    { id: "c-ask", title: "ask", updated_at: 12, status: "completed", asking: true },
    { id: "c-run", title: "run", updated_at: 11, status: "generating", generating: true },
    { id: "c-abort", title: "stop", updated_at: 23, status: "aborted" },
  ], "cursor", 200);
  const kindsOf = (id) => {
    const row = store.listOf(o, node).find((r) => r.id === id);
    return store.listDotKind(row, store.openedAt(o, node, id, "cursor"), store.primedAt(o, node, "cursor"));
  };
  opened.afterChange = {
    done: kindsOf("c-done"),
    fresh: kindsOf("c-new"),
    err: kindsOf("c-err"),
    ask: kindsOf("c-ask"),
    run: kindsOf("c-run"),
    abort: kindsOf("c-abort"),
  };
  store.markOpened(o, node, "c-done", "cursor", 20, 300);
  store.markOpened(o, node, "c-new", "cursor", 21, 301);
  opened.afterOpen = { done: kindsOf("c-done"), fresh: kindsOf("c-new"), abort: kindsOf("c-abort") };
  store.putList(o, node, [
    { id: "c-done", title: "done", updated_at: 30, status: "completed" },
    { id: "c-new", title: "new", updated_at: 21, status: "completed" },
    { id: "c-abort", title: "stop", updated_at: 23, status: "aborted" },
  ], "cursor", 400);
  opened.afterAgain = { done: kindsOf("c-done"), fresh: kindsOf("c-new") };
  store.putList(o, other, [{ id: "x-1", title: "x", updated_at: 1, status: "completed" }], "kiro", 10);
  for (let i = 0; i < store.MAX_OPENED + 5; i++) store.markOpened(o, node, "pad-" + i, "codex", 1, 1000 + i);
  const raw = JSON.parse(o.getItem(store.OPENED));
  opened.count = Object.values(raw).reduce((n, of) => n + Object.keys(of.opened || {}).length, 0);
  opened.newestKept = !!raw[node].opened["codex/pad-" + (store.MAX_OPENED + 4)];
  opened.oldestGone = !raw[node]?.opened?.["cursor/c-done"] && !raw[other]?.opened?.["kiro/x-1"];
  store.dropNodeCache(o, node);
  opened.afterDrop = [store.hostPrimed(o, node, "cursor"), store.hostPrimed(o, other, "kiro"), !!JSON.parse(o.getItem(store.OPENED) || "{}")[other]];
  store.dropNodeCache(o, other);
  opened.keyGoneWhenEmpty = o.getItem(store.OPENED);
  store.putList(o, node, [{ id: "c-1", title: "t", updated_at: 1, status: "completed" }]);
  store.clear(o);
  opened.afterClear = o.snapshot();
  opened.kinds = {
    ask: store.listDotKind({ asking: true, generating: true, status: "generating", updated_at: 1 }, 0, true),
    run: store.listDotKind({ generating: true, status: "generating", updated_at: 1 }, 0, true),
    unread: store.listDotKind({ status: "completed", updated_at: 9 }, 0, 1),
    seen: store.listDotKind({ status: "completed", updated_at: 9 }, 9, 1),
    error: store.listDotKind({ status: "error", updated_at: 9 }, 9, 1),
    first: store.listDotKind({ status: "completed", updated_at: 9 }, 0, 0),
    dot: store.listDotKind({ status: "completed", updated_at: 9, unread: true }, 0, 0),
    dotOpened: store.listDotKind({ status: "completed", updated_at: 9, unread: true }, 9, 1),
    noDot: store.listDotKind({ status: "completed", updated_at: 9, unread: false }, 0, 1),
  };
  const u = memory();
  store.putList(u, node, [
    { id: "c-dot", title: "dot", updated_at: 1, status: "completed", unread: true },
    { id: "c-read", title: "read", updated_at: 1, status: "completed", unread: false },
    { id: "c-old", title: "old", updated_at: 1, status: "completed" },
  ], "cursor", 100);
  opened.keptUnread = store.listOf(u, node).map((row) => (typeof row.unread === "boolean" ? row.unread : null));
}

// A finished ask_question on a history row is kept; extra keys and empty
// answers are not. A local draft is never written through putThread.
const askCache = {};
{
  const a = memory();
  store.putThread(a, node, "c-ask-hist", {
    title: "asks",
    bubbles: [{
      role: "tool", created_at: 1, rowid: 3,
      tool: {
        name: "ask_question", summary: "s", status: "completed", extra: "no",
        ask: {
          id: "tc-hist", title: "Pick", skipped: false, truncated: true, secret: "no",
          questions: [{ prompt: "Which?", answers: ["Alpha", ""], other: "typed", extra: "no" }, null, "x"],
        },
      },
    }],
    lastRow: 3, nextBefore: 0,
  });
  store.putThread(a, node, "c-ask-skip", {
    title: "skip",
    bubbles: [{
      role: "tool", created_at: 2, rowid: 4,
      tool: { name: "ask_question", status: "completed", ask: { id: "tc-skip", skipped: true, questions: [{ prompt: "Q" }] } },
    }],
    lastRow: 4, nextBefore: 0,
  });
  store.flush(a);
  const raw = JSON.parse(a.getItem(store.CACHE))[node].threads;
  askCache.hist = raw["c-ask-hist"].bubbles[0].tool;
  askCache.skip = raw["c-ask-skip"].bubbles[0].tool;
  askCache.draftKey = JSON.stringify(raw).includes("data-draft");
}

// Put-back drafts: taken once per conversation, never stored as text, bounded,
// dropped with the node and with the device. Sending clears the sum so the
// same words can be put back again.
const restored = {};
{
  const r = memory();
  restored.first = store.takeRestore(r, node, "c-1", 1000, "hello");
  restored.replay = store.takeRestore(r, node, "c-1", 1000, "hello");
  restored.older = store.takeRestore(r, node, "c-1", 999, "hello");
  restored.sameSumNewer = store.takeRestore(r, node, "c-1", 2000, "hello");
  restored.matchHeld = store.restoreMatch(r, node, "c-1", "hello");
  restored.matchOther = store.restoreMatch(r, node, "c-1", "world");
  restored.different = store.takeRestore(r, node, "c-1", 3000, "world");
  restored.matchAfter = store.restoreMatch(r, node, "c-1", "world");
  const row = JSON.parse(r.getItem(store.RESTORED))[node]["c-1"];
  restored.shape = typeof row.at === "number" && typeof row.sum === "string" && !Object.prototype.hasOwnProperty.call(row, "text");
  restored.keys = Object.keys(row).sort();
  store.restoreSent(r, node, "c-1");
  restored.matchAfterSent = store.restoreMatch(r, node, "c-1", "world");
  restored.afterSentSame = store.takeRestore(r, node, "c-1", 4000, "world");
  restored.afterSentOlder = store.takeRestore(r, node, "c-1", 3000, "later");
  restored.badId = store.takeRestore(r, "not-an-id", "c-1", 1, "x");
  restored.emptyConv = store.takeRestore(r, node, "", 1, "x");
  const rawIds = JSON.parse(r.getItem(store.RESTORED) || "{}");
  restored.badWrote = !!rawIds["not-an-id"];
  restored.emptyWrote = Object.prototype.hasOwnProperty.call(rawIds[node] || {}, "");
  restored.otherNode = store.takeRestore(r, other, "c-9", 1, "x");
  for (let i = 0; i < store.MAX_RESTORED + 5; i++) store.takeRestore(r, node, "c-many-" + i, 10000 + i, "t" + i);
  const mine = JSON.parse(r.getItem(store.RESTORED))[node];
  restored.count = Object.keys(mine).length;
  restored.oldestGone = !mine["c-1"];
  store.dropNodeCache(r, node);
  const afterDrop = JSON.parse(r.getItem(store.RESTORED) || "{}");
  restored.afterDrop = [afterDrop[node] ?? null, !!afterDrop[other]];
  store.clear(r);
  restored.afterClear = r.snapshot();
  const none = memory();
  none.setItem = () => {
    throw new Error("QuotaExceededError");
  };
  let threw = false;
  try {
    store.takeRestore(none, node, "c-1", 1, "lost");
  } catch {
    threw = true;
  }
  restored.fullThrew = threw;
}

process.stdout.write(
  JSON.stringify({
    listLen: list.length,
    listFirst: list[0],
    listHasExtra: Object.prototype.hasOwnProperty.call(list[0] || {}, "extra"),
    refusedBadId: store.listOf(s, "not-an-id").length,
    thread,
    keptCount: kept.length,
    keptHasC1: kept.includes("c-1"),
    keptHasOldest: kept.includes("c-old-0"),
    afterDrop,
    afterClear: s.snapshot(),
    away,
    doing,
    hostQueue,
    old,
    drafts,
    opened,
    restored,
    held,
    askCache,
    limits: { queue: store.MAX_QUEUE, preview: store.QUEUE_PREVIEW, drafts: store.MAX_DRAFTS, draft: store.MAX_DRAFT, restored: store.MAX_RESTORED, opened: store.MAX_OPENED },
  }),
);
