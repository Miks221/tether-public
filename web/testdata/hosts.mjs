// Runs web/app/store.js's host layer and web/app/hosts.js on a memory
// storage and a fake link, and prints the results as one JSON object.
// Arguments: store.js, hosts.js, dom.js.
import { pathToFileURL } from "node:url";

const store = await import(pathToFileURL(process.argv[2]).href);
const hosts = await import(pathToFileURL(process.argv[3]).href);
const dom = await import(pathToFileURL(process.argv[4]).href);
const node = "dev_" + "A".repeat(24);
const other = "dev_" + "B".repeat(24);

function memory(items) {
  const m = new Map(Object.entries(items ?? {}));
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => m.set(k, String(v)),
    removeItem: (k) => m.delete(k),
    snapshot: () => Object.fromEntries(m),
  };
}

const row = (id, title) => ({ id, title, workspace: "/w", updated_at: 5, status: "completed", generating: false });
const out = {};

// A cache written before hosts existed: Cursor only, at the top of the node's entry.
{
  const legacy = { [node]: { list: [row("c-old", "old")], threads: { "c-old": { title: "old", bubbles: [{ role: "user", text: "hi", created_at: 1 }], lastRow: 1, nextBefore: 0, updatedAt: 3 } } } };
  const s = memory({ [store.CACHE]: JSON.stringify(legacy) });
  out.legacyCursorList = store.listOf(s, node).map((c) => c.id);
  out.legacyCursorThread = store.threadOf(s, node, "c-old")?.title ?? null;
  out.legacyCodexList = store.listOf(s, node, "codex").length;
  out.legacyKiroThread = store.threadOf(s, node, "c-old", "kiro");
}

// Hosts do not see each other, and a Cursor write keeps the other hosts' data.
{
  const s = memory();
  store.putList(s, node, [row("x-1", "codex one")], "codex");
  store.putList(s, node, [row("sess_a", "kiro one"), row("sess_b", "kiro two")], "kiro");
  store.putList(s, node, [row("c-1", "cursor one")]);
  store.putThread(s, node, "same-id", { title: "from cursor", bubbles: [], lastRow: 1, nextBefore: 0 });
  store.putThread(s, node, "same-id", { title: "from codex", bubbles: [], lastRow: 2, nextBefore: 0 }, "codex");
  store.putThread(s, node, "same-id", { title: "from kiro", bubbles: [], lastRow: 3, nextBefore: 0 }, "kiro");
  out.cursorIds = store.listOf(s, node).map((c) => c.id);
  out.codexIds = store.listOf(s, node, "codex").map((c) => c.id);
  out.kiroIds = store.listOf(s, node, "kiro").map((c) => c.id);
  out.sameIdTitles = [store.threadOf(s, node, "same-id")?.title, store.threadOf(s, node, "same-id", "codex")?.title, store.threadOf(s, node, "same-id", "kiro")?.title];
  store.flush(s); // writes are held for a moment; the raw storage is read here
  out.rawHosts = Object.keys(JSON.parse(s.getItem(store.CACHE))[node].hosts ?? {}).sort();
  out.otherNodeEmpty = store.listOf(s, other, "kiro").length;
  store.putList(s, other, [row("sess_z", "other")], "kiro");
  store.dropNodeCache(s, node);
  out.afterDrop = [store.listOf(s, node).length, store.listOf(s, node, "codex").length, store.listOf(s, node, "kiro").length, store.listOf(s, other, "kiro").length];
  store.clear(s);
  out.afterClear = s.snapshot();
}

// Bad hosts are refused like bad node ids; each host keeps its own thread cap.
{
  const s = memory();
  store.putList(s, node, [row("v-1", "v")], "vscode");
  out.badHostList = store.listOf(s, node, "vscode").length;
  out.badHostRaw = s.getItem(store.CACHE);
  for (let i = 0; i < 22; i++) store.putThread(s, node, "sess_" + i, { title: "k" + i, bubbles: [], lastRow: i, nextBefore: 0 }, "kiro");
  store.putThread(s, node, "x-1", { title: "x", bubbles: [], lastRow: 1, nextBefore: 0 }, "codex");
  store.flush(s);
  const raw = JSON.parse(s.getItem(store.CACHE))[node].hosts;
  out.kiroThreads = Object.keys(raw.kiro.threads).length;
  out.kiroKeptNewest = "sess_21" in raw.kiro.threads;
  out.kiroDroppedOldest = !("sess_0" in raw.kiro.threads);
  out.codexThreads = Object.keys(raw.codex.threads).length;
}

// The adapter table and the routes.
{
  out.ids = hosts.HOST_IDS;
  out.labels = hosts.HOST_IDS.map((h) => hosts.HOSTS[h].label);
  out.codexActions = hosts.HOSTS.codex.actions;
  out.kiroActions = hosts.HOSTS.kiro.actions;
  out.cursorActions = hosts.HOSTS.cursor.actions;
  out.features = Object.fromEntries(hosts.HOST_IDS.map((h) => [h, { queue: hosts.HOSTS[h].queue, queueNow: !!hosts.HOSTS[h].queueNow, cursorQueue: !!hosts.HOSTS[h].cursorQueue, cont: hosts.HOSTS[h].cont, models: hosts.HOSTS[h].models, asks: hosts.HOSTS[h].asks, readsState: hosts.HOSTS[h].readsState }]));
  out.picks = Object.fromEntries(hosts.HOST_IDS.map((h) => [h, hosts.HOSTS[h].pick ?? null]));
  out.questions = Object.fromEntries(hosts.HOST_IDS.map((h) => [h, hosts.HOSTS[h].questions ?? ""]));
  out.hostOfUnknown = hosts.hostOf("vscode").id;
  out.hashes = [hosts.convHash("cursor", "c 1/2"), hosts.convHash("codex", "019e0000-aaaa"), hosts.convHash("kiro", "sess_a+b"), hosts.convHash("dsh", "session-1"), hosts.convHash("antigravity", "cascade01")];
  out.routes = ["/c/abc", "/c/a%2Fb", "/codex/019e0000-aaaa", "/kiro/sess_a%2Bb", "/dsh/session-1", "/antigravity/cascade01", "/kiro/", "/vscode/abc", "/new", "/"].map((h) => hosts.parseConversation(h));
}

// One refusal per action per connection.
{
  const calls = [];
  const link = {
    denied: new Set(),
    call: async (action) => {
      calls.push(action);
      if (action === "kiro.interaction.respond") throw Object.assign(new Error("denied by node"), { code: "unauthorized" });
      if (action === "kiro.open") throw Object.assign(new Error("old node"), { code: "unsupported" });
      if (action === "codex.conversation.send") throw Object.assign(new Error("Codex is still working"), { code: "unavailable" });
      return { ok: action };
    },
  };
  const attempt = async (action) => {
    try {
      return { ok: await hosts.callGuarded(link, action, { id: "x" }, "dev_DEVICE") };
    } catch (e) {
      return { message: e.message, code: e.code, guarded: !!e.guarded };
    }
  };
  out.guard = {
    first: await attempt("kiro.interaction.respond"),
    second: await attempt("kiro.interaction.respond"),
    callsAfterTwo: calls.filter((a) => a === "kiro.interaction.respond").length,
    otherAction: await attempt("kiro.conversations.list"),
    unsupportedFirst: await attempt("kiro.open"),
    unsupportedSecond: await attempt("kiro.open"),
    unsupportedCalls: calls.filter((a) => a === "kiro.open").length,
    busyFirst: await attempt("codex.conversation.send"),
    busySecond: await attempt("codex.conversation.send"),
    busyCalls: calls.filter((a) => a === "codex.conversation.send").length,
    command: hosts.grantCommand("dev_DEVICE", "codex.conversations.list", "codex.conversation.read"),
  };
}

// What a person taps is always sent; the page's own requests are not sent again once refused; what goes through forgets the refusal.
{
  let granted = false;
  const calls = [];
  const link = {
    denied: new Set(),
    call: async (action) => {
      calls.push(action);
      if (!granted) throw Object.assign(new Error("denied by node"), { code: "unauthorized" });
      return { ok: action };
    },
  };
  const respond = "kiro.interaction.respond";
  const attempt = async (opts) => {
    try {
      return { ok: await hosts.callGuarded(link, respond, {}, "dev_DEVICE", opts) };
    } catch (e) {
      return { code: e.code, guarded: !!e.guarded };
    }
  };
  const m = {};
  m.first = await attempt({ manual: true }); // sent, refused
  m.auto = await attempt(); // the page's own: not sent
  m.callsAfterAuto = calls.length;
  m.second = await attempt({ manual: true }); // tapped again: sent, refused
  m.third = await attempt({ manual: true }); // and again: a tap is always sent
  m.callsAfterThird = calls.length;
  granted = true;
  m.afterGrant = await attempt({ manual: true }); // granted on the computer, tapped again: goes through
  m.remembered = link.denied.size; // and the refusal is forgotten
  m.autoAfter = await attempt(); // so the page's own request goes too
  granted = false;
  m.refusedAgain = await attempt(); // refused again: remembered
  link.denied.clear(); // a connection that starts again, or a page seen again
  granted = true;
  m.afterReset = await attempt(); // the page's own request is asked again, and goes through
  m.cleared = link.denied.size;
  out.manual = m;
}

// What the node cut from an approval may not be seen whole.
{
  const a = (n) => "a".repeat(n);
  out.cuts = [
    hosts.askShortened({ title: "x", detail: a(496) }),
    hosts.askShortened({ title: "x", detail: a(497) }),
    hosts.askShortened({ title: "x", detail: a(500) }),
    hosts.askShortened({ title: "好".repeat(166) }), // 498 bytes
    hosts.askShortened({ title: "好".repeat(165), detail: "ok" }), // 495 bytes
    hosts.askShortened({ title: "x", detail: a(600), shortened: false }), // the node says it is whole
    hosts.askShortened({ title: "x", detail: "ok", shortened: true }), // the node says it is not
    hosts.askShortened({ title: "x" }),
    hosts.askShortened(null),
    hosts.askShortened({ title: a(500) }),
  ];
  out.nodeCut = hosts.NODE_CUT;
}

// The time on a list row.
{
  const now = new Date(2026, 10, 3, 15, 30, 0); // a Tuesday
  const at = (mo, d, h, mi) => new Date(2026, mo, d, h, mi).getTime();
  out.times = {
    none: dom.shortWhen(0, now),
    justNow: dom.shortWhen(now.getTime() - 20000, now),
    minutes: dom.shortWhen(now.getTime() - 5 * 60000, now),
    today: dom.shortWhen(at(10, 3, 9, 5), now),
    yesterday: dom.shortWhen(at(10, 2, 23, 50), now),
    weekday: dom.shortWhen(at(10, 1, 8, 0), now),
    older: dom.shortWhen(at(9, 20, 8, 0), now),
  };
}

// The cache keeps to a budget over the three hosts, and a storage that is full costs it its oldest threads, not the write.
{
  const big = "x".repeat(60000);
  const thread = (n, updatedAt) => ({ title: "t" + n, bubbles: [{ role: "assistant", text: big, created_at: 1 }], lastRow: n, nextBefore: 0, updatedAt });
  const count = (s) => {
    const c = JSON.parse(s.getItem(store.CACHE) ?? "{}")[node] ?? {};
    return Object.keys(c.threads ?? {}).length + Object.values(c.hosts ?? {}).reduce((n, h) => n + Object.keys(h.threads ?? {}).length, 0);
  };
  const budget = {};
  const s = memory();
  for (let i = 0; i < 20; i++) store.putThread(s, node, "c" + i, thread(i, 1000 + i));
  for (let i = 0; i < 20; i++) store.putThread(s, node, "x" + i, thread(i, 2000 + i), "codex");
  for (let i = 0; i < 20; i++) store.putThread(s, node, "k" + i, thread(i, 3000 + i), "kiro");
  store.flush(s); // the budget is kept as the cache goes to storage
  budget.size = s.getItem(store.CACHE).length;
  budget.threads = count(s);
  budget.newestKept = store.threadOf(s, node, "k19", "kiro") !== null;
  budget.oldestGone = store.threadOf(s, node, "c0") === null;

  // a storage that takes 300000 characters at most
  const limited = memory();
  const set = limited.setItem;
  limited.setItem = (k, v) => {
    if (String(v).length > 300000) throw new Error("QuotaExceededError");
    set(k, v);
  };
  let threw = false;
  try {
    for (let i = 0; i < 10; i++) store.putThread(limited, node, "c" + i, thread(i, 1000 + i));
  } catch {
    threw = true;
  }
  budget.quotaThrew = threw;
  store.flush(limited);
  budget.quotaSize = limited.getItem(store.CACHE).length;
  budget.quotaNewestKept = store.threadOf(limited, node, "c9") !== null;
  budget.quotaOldestGone = store.threadOf(limited, node, "c0") === null;

  // a storage that takes nothing: the write is lost, and the page does not hear of it
  const none = memory();
  none.setItem = () => {
    throw new Error("QuotaExceededError");
  };
  threw = false;
  try {
    store.putThread(none, node, "c1", thread(1, 5));
    store.putList(none, node, [row("c1", "one")]);
  } catch {
    threw = true;
  }
  budget.noneThrew = threw;
  out.budget = budget;
}

// node words of the Molten send, queue and question paths have a sentence
{
  const nodeError = (code, raw) => Object.assign(new Error(raw), { code, raw, node: true });
  out.nodeErrors = Object.fromEntries(Object.entries({
    otherApp: ["bad_request", "that queued message belongs to another app"],
    noItem: ["bad_request", "no such queue item"],
    moltenStop: ["unavailable", "interrupt: Molten did not take it"],
    moltenSend: ["unavailable", "send: Molten did not take the message"],
    moltenQueued: ["bad_request", "queued in Molten on the computer: reorder and edit it on the computer"],
    unconfirmed: ["unavailable", "failed: unconfirmed"],
    gone: ["unavailable", "gone: the computer is no longer waiting on this; it was answered or withdrawn there"],
    unread: ["unavailable", "unavailable: what waits on the computer could not be read; try again"],
    notReached: ["unavailable", "unavailable: the answer did not reach the computer; try again"],
    cardChanged: ["bad_request", "changed: this changed on the computer; look at it again before answering"],
    stopChanged: ["bad_request", "changed"],
    otherDevice: ["unavailable", "that card is being answered from another device already"],
    invalidAnswer: ["bad_request", "invalid answer"],
    strange: ["bad_request", "synthetic words the page has never seen"],
    noModel: ["bad_request", "send: Cursor offers no such model; nothing was sent"],
    noEffort: ["bad_request", "new chat: Cursor offers no such effort for that model; nothing was sent"],
    fastMax: ["bad_request", "send: Fast needs Max Mode; pick it in Cursor itself; nothing was sent"],
    effortMax: ["bad_request", "send: that effort needs Max Mode; pick it in Cursor itself; nothing was sent"],
    modelMax: ["bad_request", "send: that model needs Max Mode; pick it in Cursor itself; nothing was sent"],
    noFast: ["bad_request", "send: that model has no Fast choice; nothing was sent"],
    noReasoning: ["bad_request", "send: that model has no reasoning effort to choose; nothing was sent"],
    autoEffort: ["bad_request", "new chat: Auto does not take an effort or Fast; nothing was sent"],
    nameModel: ["bad_request", "send: name a model to set an effort; nothing was sent"],
    notInWindow: ["unsupported", "interrupt: that conversation is not in the Molten window"],
    cardOther: ["bad_request", "the card belongs to another conversation"],
    cardGone: ["bad_request", "the card is no longer shown"],
    notApproval: ["bad_request", "the card is not an approval request"],
    termsHandled: ["bad_request", "the model-terms card has already been handled"],
    noButton: ["unavailable", "the card shows no approve button"],
    noCard: ["bad_request", "no shell card is shown"],
    notApply: ["bad_request", "resume does not apply to shell cards"],
    invalidCard: ["bad_request", "invalid card"],
    workspace: ["bad_request", "workspace must be an existing absolute local folder"],
    untrusted: ["bad_request", "new chat: this workspace is not trusted in Cursor; nothing was sent"],
    queuedCursor: ["bad_request", "queued in Cursor on the computer: only delete"],
    noSteer: ["unsupported", "steer: this Cursor has no steered delivery"],
    steerOther: ["bad_request", "steer: that queued turn is not on this conversation"],
    pictures: ["unsupported", "new chat: Molten does not take pictures; nothing was sent"],
    cannotOpen: ["unsupported", "new chat: this Cursor cannot open a Molten chat; nothing was sent"],
    cannotModel: ["unsupported", "send: this Cursor cannot run a Molten chat on a chosen model; nothing was sent"],
    noModels: ["unavailable", "new chat: Molten did not list models"],
    notSent: ["unavailable", "send: the daemon did not answer and the message was not sent"],
    sessionOpened: ["unavailable", "new chat: the daemon did not answer and the session may have been opened; it was not tried again"],
    moltenDidNot: ["unavailable", "new chat: Molten did not set permissions"],
    pictureGone: ["bad_request", "an attached picture is gone; the queued message was dropped"],
    moltenInUse: ["unavailable", "new chat: Molten is in use on this computer, so only Cursor's Agents window can start one; nothing was sent"],
    windowReloading: ["unavailable", "new chat: the Cursor window is reloading; try again in a few seconds"],
    promptNotSent: ["unavailable", "new chat: opened in Cursor, but the prompt was not sent (deeplink)"],
    focusChanged: ["unavailable", "the focused Cursor conversation changed; nothing was sent or queued"],
    queueDown: ["internal", "queue unavailable"],
    emptyText: ["bad_request", "text must be non-empty, at most 64 KiB"],
    oldCancel: ["unsupported", "queue cancel: the Cursor bridge is older than this node; patch Cursor again and reload it"],
    noPerms: ["unsupported", "new chat: this Cursor cannot set session permissions; nothing was sent"],
    fastEffort: ["bad_request", "send: Fast is not available at this effort"],
    needsConfirm: ["bad_request", "models: that model asks for a confirmation; pick it in Cursor itself"],
    firstTurn: ["unavailable", "the first turn is still starting; try again in a moment"],
    unknownModel: ["bad_request", "send: refused: unknown model"],
    noStopGrant: ["unauthorized", "send: this device cannot stop a running turn; nothing was sent"],
    stopNeedsApproval: ["unauthorized", "send: stopping the running turn needs approval; nothing was sent"],
    dshDown: ["unavailable", "DSH is not running"],
    dshMissing: ["unavailable", "tether's DSH bridge is not installed"],
    dshStale: ["unavailable", "tether's DSH bridge is out of date; restart DSH"],
    agDown: ["unavailable", "Antigravity is not running; open it on this computer and try again"],
    agHub: ["unavailable", "Antigravity hub unavailable"],
    agOff: ["unavailable", "Antigravity is disabled"],
    agStart: ["unavailable", "Antigravity did not start a conversation"],
    agCard: ["unsupported", "this Antigravity card is handled on the computer"],
    agEffort: ["bad_request", "refused: no effort choice"],
    agIds: ["bad_request", "id and tool_call_id required"],
    agAsk: ["bad_request", "a question takes an answer or dismiss"],
    agAllow: ["bad_request", "an approval request takes one of its option ids"],
    dshRefuse: ["bad_request", "DSH refused the request; nothing was sent"],
    dshContinue: ["bad_request", "DSH has not continued this question; nothing was sent"],
    dshPics: ["unsupported", "DSH did not take the pictures (the selected model may take no images); nothing was sent"],
    dshAccept: ["unavailable", "DSH did not accept the request"],
    dshUnread: ["unavailable", "DSH returned an unreadable conversation"],
    dshNoID: ["unavailable", "DSH did not return a conversation id"],
    dshDismiss: ["bad_request", "DSH questions are answered, not dismissed; nothing was sent"],
    dshAnswer: ["bad_request", "answer must be non-empty text; nothing was sent"],
    dshModel: ["bad_request", "unknown model; nothing was sent"],
    dshEffort: ["bad_request", "unknown effort; nothing was sent"],
    noDefault: ["unavailable", "no default model; nothing was sent"],
    absPath: ["bad_request", "workspace must be an absolute local path"],
    promptNeed: ["bad_request", "prompt required (at most 64 KiB)"],
    stopping: ["unavailable", "the node is stopping"],
    kiroNever: ["unavailable", "Kiro has not run for this user on this computer"],
    kiroRefused: ["unavailable", "Kiro refused: synthetic"],
    kiroReach: ["unavailable", "could not reach the Kiro window"],
    kiroNoModel: ["bad_request", "this Kiro does not offer tether a choice of model; send without one; nothing was sent"],
    kiroUnknown: ["bad_request", "unknown model for this Kiro conversation (kiro.models lists them); nothing was sent"],
    kiroTake: ["unavailable", "Kiro did not take the model (synthetic); nothing was sent"],
    kiroSet: ["unavailable", "could not set the model in the Kiro window; nothing was sent"],
    kiroID: ["bad_request", "model must be a model id as kiro.models lists it"],
    kiroStart: ["unavailable", "Kiro could not start a conversation"],
    kiroReport: ["unavailable", "Kiro did not report the new conversation"],
    kiroOnly: ["unavailable", "open this folder, and only it, in a Kiro window first (with tether's bridge installed): tether starts Kiro conversations only in a project Kiro has open"],
    kiroMany: ["unavailable", "more than one Kiro window has this folder open; close the others first"],
    kiroAskWin: ["unavailable", "the Kiro window that asked is not connected"],
    codexNever: ["unavailable", "Codex has not run for this user on this computer"],
    codexClosed: ["unavailable", "the Codex app has not opened this conversation; nothing was sent"],
    codexTake: ["unavailable", "the Codex app did not take the model or effort (synthetic); nothing was sent"],
    codexSet: ["unavailable", "could not set the model or effort in the Codex app; nothing was sent"],
    codexStartApp: ["unavailable", "could not start the Codex app"],
    codexSlow: ["unavailable", "the Codex app did not start in time"],
    codexOpen: ["unavailable", "could not open the conversation in the Codex app"],
    codexOpenSlow: ["unavailable", "the Codex app did not open the conversation in time"],
    codexRefused: ["unavailable", "the Codex app refused: synthetic"],
    codexReach: ["unavailable", "could not reach the Codex app"],
    codexCLI: ["unavailable", "no codex CLI found on this computer (set [codex] executable in node.toml)"],
    codexNew: ["unavailable", "could not start the Codex conversation"],
    codexSlug: ["bad_request", "model must be a model slug"],
    codexEffort: ["bad_request", "effort is none, minimal, low, medium, high or xhigh"],
    codexRead: ["unavailable", "could not read Codex's models"],
    codexStop: ["unavailable", "could not stop the first turn"],
    projectFolder: ["bad_request", "workspace must be a project folder: not the home folder"],
  }).map(([k, [code, raw]]) => [k, hosts.errorText(nodeError(code, raw))]));
}

process.stdout.write(JSON.stringify(out));
