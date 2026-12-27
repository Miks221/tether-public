(() => {
  "use strict";
  const key = "tether.diag.v1";
  const version = new URL(document.currentScript.src).searchParams.get("v");
  const faults = new Map([
    ["startup-timeout", "启动超时"], ["view-blank", "视图持续空白"], ["shell-failed", "页面加载失败"],
    ["script", "脚本加载失败"], ["style", "样式加载失败"], ["js", "脚本异常"], ["rejection", "异步异常"],
    ["worker", "离线组件异常"], ["boot-failed", "启动出错"], ["interrupted", "启动未完成"],
    ["frame-timeout", "前台绘制超时"],
  ]);
  const labels = new Map([
    ...faults, ["launch", "开始启动"], ["app", "主脚本启动"], ["ready", "界面就绪"],
    ["hide", "转入后台"], ["show", "回到前台"], ["leave", "页面卸载"], ["restore", "恢复页面"],
    ["online", "已连接"], ["offline", "连接断开"], ["route", "切换页面"], ["update", "离线组件更新"],
    ["blank", "空白视图恢复"], ["history", "历史导航恢复"], ["bfcache", "返回缓存页"],
    ["unclean", "上次未记录正常退出"], ["retry", "手动重载"], ["resumed", "视图恢复"],
  ]);
  const pages = new Set(["list", "conversation", "approvals", "tools", "new", "notices", "notice", "confirm", "pair", "share", "error"]);
  const modules = new Set(["app", "diagnostics", "ui-mode", "nav", "store", "motion", "gesture", "bubbles", "conn", "relay", "images", "sign", "keys", "markdown", "tone-components", "style", "tone", "controls"]);
  const standalone = navigator.standalone === true || matchMedia("(display-mode: standalone)").matches;
  const number = value => Number.isSafeInteger(value) && value > 0 ? Math.min(value, 1000000) : 0;
  const byId = id => document.getElementById(id);
  function safe(entry) {
    if (!entry || !labels.has(entry.event) || !Number.isSafeInteger(entry.at) || entry.at <= 0 || entry.at > 9999999999999) return null;
    return {
      at: entry.at, event: entry.event,
      build: typeof entry.build === "string" && /^[a-f0-9]{10}$/.test(entry.build) ? entry.build : "",
      page: pages.has(entry.page) ? entry.page : "other",
      pwa: entry.pwa === true, hidden: entry.hidden === true,
      source: modules.has(entry.source) ? entry.source : "",
      line: number(entry.line), column: number(entry.column),
      bubbles: number(entry.bubbles), images: number(entry.images),
    };
  }
  let events = [];
  let pending = [];
  const recent = new Map();
  let persistent = true;
  let ready = false;
  let leaving = false;
  let warned = false;
  let blankSince = 0;
  function read() {
    try {
      const saved = JSON.parse(localStorage.getItem(key) || "{}");
      events = Array.isArray(saved?.events) ? saved.events.slice(-100).map(safe).filter(Boolean) : [];
      pending = Array.isArray(saved?.pending) ? saved.pending.slice(-4).map(safe).filter(item => item?.build && faults.has(item.event)) : [];
    } catch { console.warn("[PWA] diagnostic history unavailable"); }
  }
  read();
  window.addEventListener("storage", event => {
    if (persistent && (event.key === key || event.key === null)) read();
  });
  function save() {
    try {
      localStorage.setItem(key, JSON.stringify({ events, pending }));
    } catch {
      if (persistent) console.warn("[PWA] diagnostic storage unavailable");
      persistent = false;
    }
  }
  function record(event, source, line, column, at = Date.now(), build = version) {
    const fault = faults.has(event);
    if (recent.has(event) && at - recent.get(event) < (fault ? 10000 : 500)) return;
    const entry = safe({
      at, event, build, source, line, column, page: byId("view")?.dataset.page,
      hidden: document.hidden, pwa: standalone,
      bubbles: document.getElementsByClassName("bubble").length, images: document.images.length,
    });
    if (!entry) return;
    recent.set(event, at);
    events.push(entry);
    if (events.length > 100) events.shift();
    if (fault) {
      console.error("[PWA]", event, entry.source, entry.line, entry.column);
      if (entry.build) pending.push(entry);
      if (pending.length > 4) pending.shift();
    }
    save();
    if (fault) document.dispatchEvent(new Event("tether-fault"));
  }
  function sourceName(url) {
    if (!url || !url.startsWith(location.origin + "/app/")) return "";
    return /\/app\/([a-z-]+)\.(?:js|css)(?:\?|$)/.exec(url)?.[1] || "";
  }
  window.addEventListener("error", event => {
    const target = event.target;
    if (target === window) record("js", sourceName(event.filename), event.lineno, event.colno);
    else if (target?.tagName === "SCRIPT" || target?.rel === "modulepreload") record("script", sourceName(target.src || target.href));
    else if (target?.rel === "stylesheet") record("style", sourceName(target.href));
  }, true);
  window.addEventListener("unhandledrejection", () => record("rejection"));

  function element(tag, text, className) {
    const node = document.createElement(tag);
    if (text) node.textContent = text;
    if (className) node.className = className;
    return node;
  }
  function show(reason) {
    if (byId("pwa-diagnostics")?.open) return;
    const dialog = element("dialog", "", "local-dialog diagnostic-dialog");
    dialog.id = "pwa-diagnostics";
    dialog.setAttribute("aria-labelledby", "diagnostic-title");
    const title = element("h2", faults.get(reason) || "PWA 诊断");
    title.id = "diagnostic-title";
    const info = element("p", persistent ? "仅记录技术状态，不含对话内容。故障摘要会发送到已配对的电脑。" : "当前无法保存记录，请在关闭前导出。", "hint");
    const rows = element("ol", "", "diagnostic-events");
    for (const entry of events.slice().reverse()) {
      const row = element("li");
      const time = new Date(entry.at).toLocaleString("zh-CN", { month:"2-digit", day:"2-digit", hour:"2-digit", minute:"2-digit", second:"2-digit", hour12:false });
      const detail = entry.source ? entry.source + (entry.line ? ":" + entry.line : "") : "";
      row.append(element("time", time), element("span", labels.get(entry.event)), element("small", detail));
      if (faults.has(entry.event)) row.className = "diagnostic-fault";
      rows.append(row);
    }
    const actions = element("div", "", "dialog-actions");
    const close = element("button", "关闭", "btn");
    close.onclick = () => dialog.close();
    const copy = element("button", "复制", "btn");
    const download = element("a", "导出", "btn");
    download.id = "export-diagnostics";
    download.download = "tether-diagnostics.json";
    const report = JSON.stringify({ format: 1, events }, null, 2);
    const url = URL.createObjectURL(new Blob([report], { type: "application/json" }));
    download.href = url;
    copy.onclick = async () => {
      try {
        await navigator.clipboard.writeText(report);
        copy.textContent = "已复制";
      } catch {
        info.textContent = "无法复制，请点「导出」保存。";
      }
    };
    actions.append(close, copy, download);
    if (reason) {
      const retry = element("button", "重新加载", "btn primary");
      retry.id = "retry-diagnostics";
      retry.onclick = () => { record("retry"); location.reload(); };
      actions.append(retry);
    }
    dialog.append(title, info, rows, actions);
    dialog.addEventListener("close", () => {
      URL.revokeObjectURL(url);
      dialog.remove();
    }, { once: true });
    (document.body || document.documentElement).append(dialog);
    dialog.showModal();
  }

  function hasView() {
    const view = byId("view");
    if (!view?.childElementCount || view.inert) return false;
    for (const node of [view, byId("stack")]) {
      if (!node || node.hidden) return false;
      const style = getComputedStyle(node);
      if (style.visibility === "hidden" || Number(style.opacity) === 0) return false;
    }
    const rect = view.getBoundingClientRect();
    return rect.width > 8 && rect.height > 8 && rect.bottom > 0 && rect.right > 0 && rect.left < innerWidth && rect.top < innerHeight;
  }
  let framePending = false;
  function check() {
    if (document.hidden || leaving) return;
    const visible = ready && hasView();
    if (visible && !framePending) {
      framePending = true;
      requestAnimationFrame(() => { framePending = false; });
      if (warned) record("resumed");
      blankSince = 0;
      warned = false;
      return;
    }
    const now = performance.now();
    if (!blankSince) blankSince = now;
    if (warned || now - blankSince < 8000) return;
    warned = true;
    const reason = !ready ? "startup-timeout" : visible ? "frame-timeout" : "view-blank";
    record(reason);
    show(reason);
  }
  const startupKey = "tether.diag.start";
  function markStartup(starting) {
    try {
      if (!starting) {
        sessionStorage.removeItem(startupKey);
        return;
      }
      const previous = Number(sessionStorage.getItem(startupKey));
      if (previous > 0 && Date.now() - previous > 4000) record("interrupted");
      sessionStorage.setItem(startupKey, String(Date.now()));
    } catch { console.warn("[PWA] startup marker unavailable"); }
  }
  window.tetherDiagnostics = {
    record, show,
    ready() {
      if (ready) return;
      ready = true;
      markStartup(false);
      record("ready");
    },
    pending: () => pending.slice(),
    acknowledge(batch) {
      if (!batch?.length) return;
      pending = pending.filter(entry => !batch.some(item => item.at === entry.at && item.event === entry.event));
      save();
    },
  };
  window.addEventListener("pagehide", () => {
    leaving = true;
    if (!ready) markStartup(false);
    record("leave");
  });
  window.addEventListener("pageshow", event => {
    leaving = false;
    blankSince = 0;
    framePending = false;
    if (event.persisted) {
      if (!ready && !document.hidden) markStartup(true);
      record("restore");
    }
  });
  document.addEventListener("visibilitychange", () => {
    blankSince = 0;
    framePending = false;
    if (!ready && !leaving) markStartup(!document.hidden);
    if (!leaving) record(document.hidden ? "hide" : "show");
  });
  record("launch");
  markStartup(!document.hidden);
  document.dispatchEvent(new Event("tether-diagnostics-ready"));
  setInterval(check, 2000);
  if ("caches" in window && navigator.serviceWorker?.controller) {
    caches.match("/.tether-shell-failure", { cacheName: "tether-diagnostics-v1" }).then(async response => {
      if (!response) return;
      const { at, build } = await response.json();
      record("shell-failed", "", 0, 0, at, build);
      if (persistent) {
        const cache = await caches.open("tether-diagnostics-v1");
        await cache.delete("/.tether-shell-failure");
      }
    }).catch(() => console.warn("[PWA] diagnostic cache unavailable"));
  }
})();
