// Runs the display-state functions of web/app/conn.js (no page, no network)
// and prints the results as one JSON object. Argument: conn.js.
import { pathToFileURL } from "node:url";

const conn = await import(pathToFileURL(process.argv[2]).href);
const out = {};
const t0 = 1_800_000_000_000;
const env = (ms, onLine = true) => ({ now: t0 + ms, onLine });
const link = (state, o = {}) => ({ state, fails: 0, lostAt: t0, everOnline: false, why: null, ...o });
const show = (l, e) => {
  const d = conn.display(l, e);
  return [d.state, d.why ?? "", d.first === true, conn.label(l, d)];
};

// All seven link states, a moment after the link was made or lost.
out.states = {
  connecting: show(link("connecting"), env(100)),
  online: show(link("online", { everOnline: true }), env(100)),
  dropped: show(link("dropped", { everOnline: true, fails: 0 }), env(100)),
  offline: show(link("offline", { everOnline: true, fails: 1 }), env(100)),
  unreachable: show(link("unreachable", { everOnline: true, fails: 1 }), env(100)),
  busy: show(link("busy", { everOnline: true, fails: 1 }), env(100)),
  stopped: show(link("stopped", { everOnline: true, why: { status: "版本不符，请刷新页面" } }), env(100)),
};

// The trying period: until the third failed attempt in a row, or 8 s after
// the loss, whichever is later.
const trying = (state, fails, ms, o = {}) => show(link(state, { everOnline: true, fails, ...o }), env(ms));
out.trying = {
  justLost: trying("dropped", 0, 0),
  twoFailsLate: trying("offline", 2, 60_000),
  threeFailsEarly: trying("offline", 3, 7_999),
  threeFailsAt8s: trying("offline", 3, 8_000),
  threeFailsUnreachable: trying("unreachable", 3, 9_000),
  threeFailsDropped: trying("dropped", 5, 30_000),
  fourthFailLater: trying("offline", 4, 20_000),
  neverOnlineTrying: show(link("unreachable", { fails: 1 }), env(2_000)), // the first connection keeps saying 连接中
  neverOnlineGaveUp: show(link("unreachable", { fails: 3 }), env(9_000)),
  retryStartsOver: trying("connecting", 0, 100, { lostAt: t0 }),
  backOnline: show(link("online", { everOnline: true, fails: 0 }), env(100)),
};
out.limits = { fails: conn.TRY_FAILS, ms: conn.TRY_MS, probeAfter: conn.PROBE_AFTER, probeWait: conn.PROBE_WAIT, hiddenProbe: conn.HIDDEN_PROBE, wakeWait: conn.WAKE_WAIT, wakeMs: conn.WAKE_MS, stripAfter: conn.STRIP_AFTER };

// A link lost right after the page was seen again is made again at once,
// once for each time the page is seen again.
{
  const woke = t0;
  const a = {};
  const b = {};
  out.quick = [
    conn.quick(a, t0 + 300, woke), // lost a moment after the page came back
    conn.quick(a, t0 + 900, woke), // and lost again: the backoff this time
    conn.quick(b, t0 + 900, woke), // another node's link has its own turn
    conn.quick(a, t0 + 60_000 + 300, woke + 60_000), // the page slept and came back once more
    conn.quick({}, t0 + conn.WAKE_MS, woke), // long after the page came back
    conn.quick({}, t0 + 300, 0), // a page that was never hidden
  ];
}

// navigator.onLine false: offline at once, whatever the link believes;
// except a link that stopped, which says its own reason.
out.noNetwork = {
  online: show(link("online", { everOnline: true }), env(100, false)),
  connecting: show(link("connecting"), env(100, false)),
  dropped: show(link("dropped", { everOnline: true }), env(100, false)),
  stopped: show(link("stopped", { why: { status: "电脑公钥不符，请重新配对" } }), env(100, false)),
  unknown: show(link("online", { everOnline: true }), { now: t0, onLine: undefined }), // a browser that does not say counts as having a network
};

// The browser's word against the link's: a frame heard after the browser
// said the network went shows the link connected all the same.
out.netUp = [
  conn.netUp({ state: "online", heard: 5 }, true, 9),
  conn.netUp({ state: "online", heard: 5 }, false, 9), // nothing heard since: offline
  conn.netUp({ state: "online", heard: 10 }, false, 9), // heard since: the link works
  conn.netUp({ state: "dropped", heard: 10 }, false, 9), // not online: the browser's word stands
  conn.netUp({ state: "online", heard: 1 }, false, 0), // a page that started with a browser saying offline
];

// The second half of an offline line, and the clock.
{
  const now = new Date(2026, 10, 12, 15, 30, 0);
  const at = (mo, d, h, mi) => new Date(2026, mo, d, h, mi).getTime();
  const off = { state: "offline", why: "offline" };
  out.asOf = [
    conn.asOf(off, at(10, 12, 12, 3), now),
    conn.asOf(off, at(10, 11, 9, 5), now),
    conn.asOf(off, 0, now),
    conn.asOf({ state: "offline", why: "stopped" }, at(10, 12, 12, 3), now),
    conn.asOf({ state: "connecting" }, at(10, 12, 12, 3), now),
    conn.asOf({ state: "online" }, at(10, 12, 12, 3), now),
  ];
  out.clock = [conn.clock(at(10, 12, 0, 7), now), conn.clock(at(0, 2, 23, 59), now)];
}

// What counts as "not connected, nothing sent".
{
  const e = (m) => new Error(m);
  out.notConnected = [
    conn.notConnected(e(conn.NOT_CONNECTED)),
    conn.notConnected(e(conn.NOT_SENT)),
    conn.notConnected(e("没答上：" + conn.NOT_CONNECTED)), // worded again around the link's own words
    conn.notConnected(e("连接断开：这个请求可能已送达电脑，稍后刷新确认结果")), // may have arrived: that is told
    conn.notConnected(e("node 没有及时回应")),
    conn.notConnected(null),
    conn.notConnected({ message: 7 }),
  ];
  out.words = { notConnected: conn.NOT_CONNECTED, notYet: conn.NOT_YET };
}

process.stdout.write(JSON.stringify(out));
