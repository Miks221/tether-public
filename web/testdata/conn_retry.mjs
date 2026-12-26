import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

const app = readFileSync(process.argv[2], "utf8");
const connection = readFileSync(process.argv[3], "utf8");
const beginning = app.indexOf("class Link {");
const ending = app.indexOf("\nconst links = [];", beginning);
assert.ok(beginning >= 0 && ending > beginning);

function fixture() {
  let now = 1800000000000;
  let sequence = 0;
  const timers = new Map();
  const sockets = [];
  const events = new Map();
  const listen = (name, callback) => events.set(name, callback);
  const context = vm.createContext({
    Date: { now: () => now },
    Math: Object.assign(Object.create(Math), { random: () => 0 }),
    setTimeout: (callback, delay = 0) => {
      const timer = ++sequence;
      timers.set(timer, { at: now + delay, callback });
      return timer;
    },
    clearTimeout: (timer) => timers.delete(timer),
    setInterval() {},
    document: { visibilityState: "visible", addEventListener: listen },
    window: { addEventListener: listen },
    linkShown() {},
    linkChanged() {},
    wentAway() {},
    metrics: { state() {} },
    VERSION: 1,
    NODE_ID: /^dev_[A-Z2-7]{24}$/,
    POOL_RETRY: [3000, 10000, 30000, 60000],
    STOPPED: { refused: { status: "refused" } },
    wakePoolComputers() {},
    save() {},
  });
  context.conn = vm.runInContext(connection.replace(/^import .*;$/gm, "").replace(/^export /gm, "") + "\n;({retryDelay, watch, ATTEMPT_MS, YOUNG_MS, quick})", context);
  const Link = vm.runInContext(app.slice(beginning, ending) + "\n;Link", context);
  Link.prototype.openRelay = Link.prototype.openDirect = function () {
    sockets.push({ link: this, at: now });
    if (this.failWith) context.setTimeout(() => this.lost({ state: this.failWith }), 0);
    return { close() {} };
  };
  Link.prototype.prime = function () {};
  const links = [];
  function make(options = {}) {
    const node = { id: "dev_" + "A".repeat(24), via: "relay" };
    const link = new Link(node, options);
    links.push(link);
    return link;
  }
  const retryBinding = app.match(/retry: \(l\) => (l\.retryNow\([^\n]*\)),/);
  assert.ok(retryBinding);
  const retry = vm.runInContext("(l) => " + retryBinding[1], context);
  context.conn.watch({ links: () => links, retry, ask: async () => false, drop: (link) => link.drop(), shown() {} });
  function advance(duration) {
    const until = now + duration;
    let turns = 0;
    for (;;) {
      const next = [...timers.entries()].sort((first, second) => first[1].at - second[1].at)[0];
      if (!next || next[1].at > until) break;
      assert.ok(++turns < 10000, "timer loop");
      now = next[1].at;
      timers.delete(next[0]);
      next[1].callback();
    }
    now = until;
  }
  return { context, make, links, timers, sockets, events, advance, now: () => now };
}

{
  const test = fixture();
  for (const [state, minimum, maximum] of [["offline", 30000, 120000], ["busy", 65000, 120000], ["dropped", 1000, 15000]]) {
    let backoff = 1000;
    for (let attempt = 0; attempt < 8; attempt++) {
      const low = test.context.conn.retryDelay(state, backoff, false, 0);
      const high = test.context.conn.retryDelay(state, backoff, false, 1);
      assert.ok(low.wait >= minimum && low.wait <= maximum);
      assert.equal(high.wait, low.wait * 1.25);
      assert.ok(low.backoff <= maximum);
      backoff = low.backoff;
    }
  }
  assert.equal(test.context.conn.retryDelay("dropped", 8000, true).wait, 0);
  assert.equal(test.context.conn.retryDelay("busy", 1000, true).wait, 65000);
  assert.equal(test.context.conn.retryDelay("offline", 1000, true).wait, 30000);
}

{
  const test = fixture();
  for (let index = 0; index < 8; index++) {
    const link = test.make();
    link.failWith = "offline";
    link.lost({ state: "offline" });
  }
  for (let elapsed = 0; elapsed < 60000; elapsed += 100) {
    for (const event of ["visibilitychange", "pageshow", "online"]) test.events.get(event)();
    test.advance(100);
  }
  assert.equal(test.sockets.length, 16, "eight offline computers stay below twenty attempts in the first minute despite repeated wake events");
  assert.ok(test.links.every((link) => link.fails === 2 && link.backoff === 120000));
  assert.equal(test.timers.size, 8);
  test.advance(60000);
  assert.equal(test.sockets.length, 24);
  assert.ok(test.links.every((link) => link.fails === 3));
}

{
  const test = fixture();
  const link = test.make();
  let rejected = 0;
  link.pending.set("send", { timer: 0, reject(error) { assert.equal(error.maybeDelivered, true); rejected++; } });
  link.lost({ state: "busy" });
  const until = link.busyUntil;
  for (let elapsed = 0; elapsed < 64000; elapsed += 1000) {
    link.connect();
    link.retryNow();
    link.retryNow(true);
    for (const event of ["visibilitychange", "pageshow", "online"]) test.events.get(event)();
    test.advance(1000);
  }
  assert.equal(test.sockets.length, 1);
  assert.equal(test.timers.size, 1);
  assert.equal(link.busyUntil, until);
  assert.equal(link.state, "busy");
  assert.equal(rejected, 1);
  assert.equal(link.pending.size, 0);
  test.advance(1000);
  assert.equal(test.sockets.length, 2);
  link.connect();
  link.retryNow(true);
  assert.equal(test.sockets.length, 2, "an in-flight attempt is not restarted");
  link.frame({ kind: "hello", versions: [1], node: link.node.id });
  assert.equal(link.busyUntil, 0);
  assert.equal(link.backoff, 1000);
  assert.equal(link.state, "online");
  assert.equal(test.timers.size, 0);
  link.connect();
  assert.equal(test.sockets.length, 2, "a healthy connection is not replaced");
}

{
  const test = fixture();
  const link = test.make();
  link.lost({ state: "offline" });
  link.retryNow();
  assert.equal(link.state, "connecting");
  assert.equal(link.fails, 0);
  assert.equal(test.sockets.length, 2);
  assert.equal(test.timers.size, 1);
  test.advance(2000);
  test.events.get("online")();
  assert.equal(test.sockets.length, 2, "wake leaves an ongoing attempt alone");
  link.lost({ state: "dropped" });
  const backoff = link.backoff;
  test.events.get("pageshow")();
  assert.equal(test.sockets.length, 3, "a broken network path recovers immediately");
  assert.equal(link.backoff, backoff, "automatic wake preserves accumulated backoff");
  assert.equal(link.fails, 1);
  link.close();
  link.connect();
  link.retryNow();
  test.advance(180000);
  assert.equal(test.sockets.length, 3);
}

{
  const test = fixture();
  const current = test.make();
  const other = test.make();
  current.lost({ state: "offline" });
  other.lost({ state: "offline" });
  const mounting = app.match(/conn\.mount\(\{ status:.*?retry: (.*?), refresh:/);
  assert.ok(mounting);
  test.context.cur = () => current;
  test.context.links = test.links;
  vm.runInContext("(" + mounting[1] + ")()", test.context);
  assert.equal(test.sockets.filter((socket) => socket.link === current).length, 2);
  assert.equal(test.sockets.filter((socket) => socket.link === other).length, 1);
}

{
  const test = fixture();
  const held = test.make({ hold: true });
  for (const event of ["visibilitychange", "pageshow", "online"]) test.events.get(event)();
  assert.equal(held.held, true);
  assert.equal(test.sockets.length, 0);
  const start = app.indexOf("function chooseNode(");
  const end = app.indexOf("\n}", start) + 2;
  Object.assign(test.context, {
    state: { current: "other" },
    chosen: held,
    cur: () => null,
    closeNodeMenu() {},
    animateNodeChoice() {},
    nav: { go: () => true },
    showStatus() {},
    renderAttention() {},
    refreshStatus() {},
  });
  vm.runInContext(app.slice(start, end) + "\nchooseNode(chosen)", test.context);
  assert.equal(held.held, false);
  assert.equal(test.sockets.length, 1);
}

{
  const test = fixture();
  const held = test.make({ hold: true });
  const start = app.indexOf("function takeNodeFragment(");
  const end = app.indexOf("\n}", start) + 2;
  Object.assign(test.context, {
    state: { current: "other", nodes: [held.node] },
    cur: () => held,
    location: { hash: "#/at/" + held.node.id + "/", pathname: "/", search: "" },
    history: { replaceState() {} },
  });
  assert.equal(vm.runInContext(app.slice(start, end) + "\ntakeNodeFragment()", test.context), true);
  assert.equal(held.held, false);
  assert.equal(test.sockets.length, 1);
}

{
  const test = fixture();
  const link = test.make();
  link.node.pool = true;
  link.lost({ stop: "refused" });
  assert.equal(link.poolTries, 1);
  test.advance(2999);
  assert.equal(test.sockets.length, 1);
  test.advance(1);
  assert.equal(test.sockets.length, 2);
  link.node.pool = false;
  link.lost({ stop: "refused" });
  link.retryNow();
  link.connect();
  test.advance(180000);
  assert.equal(test.sockets.length, 2);
  assert.equal(link.stopped, true);
}

process.stdout.write("connection retry scheduling passed\n");
