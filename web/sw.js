// tether service worker: the app shell (the files below) comes from this
// cache first, so coming back does not wait on the network. V is the
// shell's version, which the server writes in from the files' content
// (web.go); every script and style address carries it, so a new version is
// a new set of addresses and a new cache, and the old one is dropped when
// the new worker takes over (the page then reloads). The page registers
// this file with updateViaCache "none" and asks for an update on every
// load, which is how a new version is found. Only the shell files below
// are ever cached; a file that is not in the cache yet comes from the
// network and is kept. /ws, /pair, /config.json and /relay/ are never
// touched. Fetches use cache: "no-store" because Cloudflare rewrites
// Cache-Control for the phone and WKWebView then kept an old CSS.

const V = "@@v@@";
const CACHE = "tether-shell-" + V;
const DIAGNOSTICS = "tether-diagnostics-v1";
const IMAGES = "tether-images-v1"; // the pictures of conversations (images.js), kept across versions
const VERSIONED = [
  "/app/activity.js",
  "/app/app.js",
  "/app/approvals.js",
  "/app/attach.js",
  "/app/bubbles.js",
  "/app/conn.js",
  "/app/devices.js",
  "/app/diagnostics.js",
  "/app/dom.js",
  "/app/dropdown.js",
  "/app/e2e.js",
  "/app/gesture.js",
  "/app/hosts.js",
  "/app/images.js",
  "/app/keys.js",
  "/app/login.js",
  "/app/markdown.js",
  "/app/motion.js",
  "/app/nav.js",
  "/app/plugins.js",
  "/app/quick-replies.js",
  "/app/relay.js",
  "/app/reorder.js",
  "/app/scan.js",
  "/app/share.js",
  "/app/shortcode-families.json",
  "/app/shortcode.js",
  "/app/sign.js",
  "/app/store.js",
  "/app/usage.js",
  "/app/style.css",
  "/app/controls.css",
  "/app/ui-mode.js",
  "/app/tone-components.js",
  "/app/tone.css",
  "/app/tone-fonts.css",
  "/app/vendor/tone-1.2.0/tone.css",
  "/app/vendor/tone-1.2.0/latin/inter-variable.woff2",
  "/app/vendor/tone-1.2.0/latin/inter-variable-italic.woff2",
  "/app/vendor/tone-1.2.0/latin/instrument-sans-latin.woff2",
  "/app/vendor/tone-1.2.0/latin/instrument-sans-latin-italic.woff2",
  "/app/vendor/tone-1.2.0/mono/ibm-plex-mono-400.woff2",
  "/app/vendor/tone-1.2.0/mono/ibm-plex-mono-500.woff2",
  "/app/vendor/tone-1.2.0/mono/ibm-plex-mono-600.woff2",
  "/app/vendor/tone-1.2.0/mono/ibm-plex-mono-400-italic.woff2",
  "/app/vendor/tweetnacl-1.0.3/nacl-fast.min.js",
];
// Kept like the shell's files, but fetched when first asked for and not when
// the worker installs: the pairing code's decoder is a quarter of a megabyte
// that a new version of the shell would otherwise download again for a page
// that scans once.
const LAZY = [
  "/app/install-command.js",
  "/app/install.css",
  "/app/install.js",
  "/app/vendor/jsqr-1.4.0/jsQR.js",
];
const SHELL = ["/", "/manifest.webmanifest", "/app/icons/icon-192.png", "/app/icons/icon-512.png", ...VERSIONED.map((p) => p + "?v=" + V)];
const NEVER = ["/ws", "/pair", "/config.json"];
const SHELL_URLS = new Set([...SHELL, ...LAZY.map((p) => p + "?v=" + V)].map((path) => new URL(path, self.location.origin).href));

function putShell(cache) {
  return Promise.all(
    SHELL.map((path) =>
      fetch(path, { cache: "no-store" }).then((res) => {
        if (!res.ok) throw new Error(path);
        return cache.put(path, res);
      }),
    ),
  );
}

self.addEventListener("install", (event) => {
  event.waitUntil(caches.open(CACHE).then(putShell).then(() => self.skipWaiting()));
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) => Promise.all(keys.filter((k) => k !== CACHE && k !== IMAGES && k !== DIAGNOSTICS).map((k) => caches.delete(k))))
      .then(() => self.clients.claim()),
  );
});

async function shellAttempt(task, timeout) {
  let timer;
  try {
    return await Promise.race([task(), new Promise(resolve => { timer = setTimeout(() => resolve(null), timeout); })]);
  } catch {
    console.warn("[PWA] shell read failed");
    return null;
  } finally {
    clearTimeout(timer);
  }
}

async function serveShell(request, url) {
  const cached = await shellAttempt(() => caches.match(url.href, { cacheName: CACHE }), 4000);
  if (cached) return cached;
  const response = await shellAttempt(() => fetch(request, { cache: "no-store" }), 20000);
  if (response?.ok) {
    const copy = response.clone();
    caches.open(CACHE).then(cache => cache.put(url.href, copy)).catch(() => console.warn("[PWA] shell cache write failed"));
    return response;
  }
  const navigation = request.mode === "navigate" && url.pathname === "/";
  if (navigation || url.pathname === "/app/diagnostics.js") {
    await shellAttempt(async () => {
      const cache = await caches.open(DIAGNOSTICS);
      await cache.put("/.tether-shell-failure", new Response(JSON.stringify({ at: Date.now(), build: V })));
    }, 1000);
  }
  if (!navigation) return response || Response.error();
  return new Response('<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>tether</title><h2>页面暂时无法加载</h2><p>请检查网络后再试。诊断代码：shell-failed</p><a href="/index.html">重新打开 tether</a></html>', {
    status: 503,
    headers: { "Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", "Content-Security-Policy": "default-src 'none'; base-uri 'none'; frame-ancestors 'none'" },
  });
}

self.addEventListener("fetch", (event) => {
  const url = new URL(event.request.url);
  if (event.request.method !== "GET" || url.origin !== location.origin) return;
  if (NEVER.includes(url.pathname) || url.pathname.startsWith("/relay/")) return;
  url.hash = "";
  if (event.request.mode === "navigate" && url.pathname === "/") url.search = "";
  if (!SHELL_URLS.has(url.href)) return;
  event.respondWith(serveShell(event.request, url));
});
// Web Push from the node: {t, id, s, n, nd} and nothing else (no titles or
// text; the page reads the request end to end). nd is the computer that
// holds the request. A new request shows one notification tagged with its
// id; when it settles anywhere the node pushes again with the same tag,
// which replaces the notification here (iOS wants every push to show one,
// so it cannot simply vanish). A tap opens the request on that computer.
// A new paired device shows fixed words. A conversation push (done, error,
// ask) also names the computer (pc), the host (h), the conversation (c)
// with its title (ti) and the node (nd); an ask in a conversation an agent
// started also names that agent's host (o) and, when this device may read
// it, its title (ot). It replaces the conversation's
// earlier one and a tap opens that conversation on that computer. A notice
// push (t "notice") carries the notice's id, its title (ti), its source
// (src), the computer (pc) and the node (nd), never its body; it is tagged
// with the id and a tap opens that notice on that computer.
const SETTLED = { approved: "已同意", edited: "已改稿后同意", rejected: "已拒绝", chosen: "已选择", expired: "已过期", withdrawn: "已撤回" };
const CONV_HOSTS = { cursor: ["Cursor", "c"], codex: ["Codex", "codex"], kiro: ["Kiro", "kiro"], dsh: ["DSH", "dsh"], antigravity: ["Antigravity", "antigravity"], claude: ["Claude Code", "claude"] };
const CONFIRM_SOURCES = { dingduty: "钉钉", "tether-auth": "tether" };
const CONV_TITLES = { done: "本轮回复已结束", error: "对话出错停下了", ask: "对话在等你回答" };
const QUEUE_STUCK = { stopped: "上一轮已停止", failed: "上一轮出错", interrupted: "上一轮已停止", uncertain: "上一轮没确认发出", surface: "电脑上的 Cursor 暂时连不上", ask: "对话在等你回答", unreachable: "电脑上的 Cursor 暂时连不上", subagents: "后台子任务还在跑" };
const str = (v, max) => (typeof v === "string" ? v.slice(0, max) : "");
function confirmHref(d) {
  const raw = typeof d.id === "string" ? d.id.slice(0, 128) : "";
  if (!raw) return "";
  const id = encodeURIComponent(raw);
  const node = /^dev_[A-Z2-7]{24}$/.test(d.nd || "") ? d.nd : "";
  return node ? `/#/confirm/${node}/${id}` : `/#/confirm/${id}`;
}
function convNotice(m, id) {
  const host = CONV_HOSTS[m.h];
  if (!host) return null;
  const conv = /^[A-Za-z0-9._:-]{1,128}$/.test(m.c || "") ? m.c : "";
  const node = /^dev_[A-Z2-7]{24}$/.test(m.nd || "") ? m.nd : "";
  const route = conv ? `${host[1]}/${encodeURIComponent(conv)}` : "";
  const href = route ? (node ? `/#/at/${node}/${route}` : `/#/${route}`) : "/";
  const pc = str(m.pc, 64);
  const ti = str(m.ti, 64);
  const stuck = m.t === "error" && QUEUE_STUCK[m.r];
  const status = m.t === "error" && m.r === "billing" ? "账单或余额异常，已停止自动续跑" :
    m.t === "error" && m.r === "limit" ? "自动续跑已达上限" : stuck ? "排队的消息没发出" : m.t === "ask" && m.r === "approval" ? "对话要你批准" : CONV_TITLES[m.t];
  // the title says which app and what happened in fixed words; the conversation, why and the computer go under it
  const title = `${host[0]} · ${status}`;
  const origin = m.t === "ask" && CONV_HOSTS[m.o];
  const ot = str(m.ot, 64);
  const from = origin ? (ot ? `由 ${origin[0]} 对话「${ot}」发起` : `由 ${origin[0]} 对话发起`) : "";
  const body = [ti, stuck || "", from, pc].filter(Boolean).join(" · ") || "打开看看";
  return [title, { body, tag: id || "tether-conv", data: { href }, icon: "/app/icons/icon-192.png" }];
}
function noticeShown(m, id) {
  const node = /^dev_[A-Z2-7]{24}$/.test(m.nd || "") ? m.nd : "";
  const href = id ? (node ? `/#/notice/${node}/${encodeURIComponent(id)}` : `/#/notice/${encodeURIComponent(id)}`) : "/";
  const src = str(m.src, 32);
  const body = [str(m.pc, 64), (Object.hasOwn(CONFIRM_SOURCES, src) && CONFIRM_SOURCES[src]) || src].filter(Boolean).join(" · ");
  // a caller picks notice ids, so the tag is kept apart from confirmation and conversation tags
  return [str(m.ti, 64) || "新通知", { body, tag: id ? "notice:" + id : "tether-notice", data: { href }, icon: "/app/icons/icon-192.png" }];
}
self.addEventListener("push", (event) => {
  let m = {};
  try {
    m = event.data ? event.data.json() : {};
  } catch (_) {
    m = {};
  }
  const id = typeof m.id === "string" ? m.id.slice(0, 128) : "";
  const n = Number.isInteger(m.n) ? m.n : 0;
  if (m.t === "paired") {
    event.waitUntil(self.registration.showNotification("新设备已配对", { body: "一台设备刚用通行密钥配上了电脑；不是你的话，在电脑上 tether devices revoke 并撤销通行密钥。", tag: id || "tether-paired", data: { id: "" }, icon: "/app/icons/icon-192.png" }));
    return;
  }
  if (m.t === "resume_limit") {
    event.waitUntil(self.registration.showNotification("自动续跑已达上限", { body: "有对话停住了，自动续跑试到了上限，打开看看。", tag: id || "tether-resume", data: { id: "" }, icon: "/app/icons/icon-192.png" }));
    return;
  }
  if (m.t === "notice") {
    event.waitUntil(self.registration.showNotification(...noticeShown(m, id)));
    return;
  }
  if (m.t in CONV_TITLES) {
    const shown = convNotice(m, id) || [CONV_TITLES[m.t], { body: "打开看看", tag: id || "tether-conv", data: { href: "/" }, icon: "/app/icons/icon-192.png" }];
    event.waitUntil(self.registration.showNotification(...shown));
    return;
  }
  const settled = m.t === "settled";
  const title = settled ? "确认已处理" : "有待确认";
  const src = CONFIRM_SOURCES[id.split(":")[0]];
  const body = settled ? `${SETTLED[m.s] || "已处理"}${n > 0 ? `，还有 ${n} 条等你确认` : ""}` : (src ? src + " · " : "") + (n > 1 ? `${n} 条等你确认` : "点开查看");
  event.waitUntil(self.registration.showNotification(title, { body, tag: id || "tether-confirm", data: { id, href: confirmHref(m) }, icon: "/app/icons/icon-192.png", silent: settled }));
});
self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const data = event.notification.data || {};
  const href = typeof data.href === "string" && data.href.startsWith("/#/") ? data.href : "";
  const target = new URL(href || (data.id ? "/#/confirm/" + encodeURIComponent(data.id) : "/"), self.location.origin).href;
  event.waitUntil(
    self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((list) => {
      for (const c of list) {
        if (new URL(c.url).origin === self.location.origin && "focus" in c) {
          return c.focus().then((w) => (w && "navigate" in w ? w.navigate(target) : undefined));
        }
      }
      return self.clients.openWindow(target);
    }),
  );
});
