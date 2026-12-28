// Pictures a Cursor reply shows the way Cursor does, ![alt](path): markdown.js
// paints each as a card, and this loads it from the node (conversation.image)
// once the card comes near the screen. A picture of AUTO_MAX or less loads by
// itself; a larger one says its size and loads on a tap, with a progress bar.
// What arrives is kept on this device only (Cache Storage, IMAGE_CACHE_MAX in
// all, the least recently seen dropped first); the relay keeps nothing.

import { el, iconButton } from "./dom.js";
import { errorRawMuted, errorText } from "./hosts.js";
import { reduced, zoomFrom } from "./motion.js";

export const AUTO_MAX = 512 << 10;
// What loads by itself is this device's choice (工具 › 界面设置): 0 is none,
// Infinity is every picture the node serves.
const AUTO_KEY = "tether.ui.image-auto";
export const AUTO_CHOICES = [0, 256 << 10, AUTO_MAX, 1 << 20, 2 << 20, 5 << 20, Infinity];
export function autoMax() {
  try {
    const v = localStorage.getItem(AUTO_KEY);
    if (v === "all") return Infinity;
    const n = Number(v);
    if (v !== null && AUTO_CHOICES.includes(n)) return n;
  } catch { /* the default */ }
  return AUTO_MAX;
}
export function nextAutoMax() {
  const n = AUTO_CHOICES[(AUTO_CHOICES.indexOf(autoMax()) + 1) % AUTO_CHOICES.length];
  try { localStorage.setItem(AUTO_KEY, n === Infinity ? "all" : String(n)); } catch { /* this page only */ }
  return n;
}
export const autoText = (n) => (n === 0 ? "不自动" : n === Infinity ? "全部" : sizeText(n));
const CHUNK = 512 << 10;
const IMAGE_CACHE = "tether-images-v1";
const INDEX = "tether.images.v1"; // key -> {b: bytes, t: last seen ms}
const IMAGE_CACHE_MAX = 100 << 20;
const PARALLEL = 2;

const shown = new Map(); // key -> object URL, for this page's life
const SHOWN_MAX = 16; // object URLs kept; the rest are revoked if not in the DOM
let running = 0;
const waiting = [];

const cacheOK = () => typeof caches !== "undefined" && window.isSecureContext;
const cacheURL = (key) => new URL("/__tether-image/" + encodeURIComponent(key), location.origin).href;

function readIndex() {
  try {
    const v = JSON.parse(localStorage.getItem(INDEX) || "{}");
    return v && typeof v === "object" ? v : {};
  } catch {
    return {};
  }
}

function writeIndex(index) {
  try { localStorage.setItem(INDEX, JSON.stringify(index)); } catch { /* the cache only gets smaller */ }
}

async function cacheGet(key) {
  if (!cacheOK()) return null;
  try {
    const hit = await (await caches.open(IMAGE_CACHE)).match(cacheURL(key));
    if (!hit) return null;
    const index = readIndex();
    if (index[key]) {
      index[key].t = Date.now();
      writeIndex(index);
    }
    return await hit.blob();
  } catch {
    return null;
  }
}

async function cachePut(key, blob) {
  if (!cacheOK() || blob.size > IMAGE_CACHE_MAX) return;
  try {
    const cache = await caches.open(IMAGE_CACHE);
    const index = readIndex();
    index[key] = { b: blob.size, t: Date.now() };
    let total = Object.values(index).reduce((n, e) => n + (Number(e?.b) || 0), 0);
    for (const [k] of Object.entries(index).sort((a, b) => (a[1]?.t || 0) - (b[1]?.t || 0))) {
      if (total <= IMAGE_CACHE_MAX || k === key) continue;
      total -= Number(index[k]?.b) || 0;
      delete index[k];
      await cache.delete(cacheURL(k));
    }
    await cache.put(cacheURL(key), new Response(blob, { headers: { "content-type": blob.type } }));
    writeIndex(index);
  } catch { /* not kept: it loads again next time */ }
}

// dropImages forgets what was kept of one node's pictures, or of all.
export async function dropImages(nodeId) {
  const index = readIndex();
  const gone = Object.keys(index).filter((k) => !nodeId || k.startsWith(nodeId + "|"));
  for (const k of gone) delete index[k];
  if (nodeId) writeIndex(index);
  else try { localStorage.removeItem(INDEX); } catch { /* nothing kept */ }
  if (!cacheOK()) return;
  try {
    if (!nodeId) {
      await caches.delete(IMAGE_CACHE);
      return;
    }
    const cache = await caches.open(IMAGE_CACHE);
    await Promise.all(gone.map((k) => cache.delete(cacheURL(k))));
  } catch { /* nothing kept */ }
}

function slot(fn) {
  return new Promise((resolve, reject) => {
    const go = () => {
      running += 1;
      fn().then(resolve, reject).finally(() => {
        running -= 1;
        waiting.shift()?.();
      });
    };
    if (running < PARALLEL) go();
    else waiting.push(go);
  });
}

function sizeText(n) {
  return n >= 1 << 20 ? `${+(n / (1 << 20)).toFixed(1)} MB` : `${Math.max(1, Math.round(n / 1024))} KB`;
}
function status(card, state, text) {
  card.dataset.state = state;
  card.querySelector(".md-image-status").textContent = text || "";
  const tap = state === "big" || state === "error";
  if (tap) {
    card.setAttribute("role", "button");
    card.tabIndex = 0;
  } else {
    card.removeAttribute("role");
    card.removeAttribute("tabindex");
  }
}

function showBlob(card, key, url) {
  const held = (u) => u && [...document.images].some((img) => img.src === u);
  if (shown.has(key)) {
    const prev = shown.get(key);
    shown.delete(key);
    if (prev && prev !== url && !held(prev)) {
      try { URL.revokeObjectURL(prev); } catch { /* already gone */ }
    }
  }
  shown.set(key, url);
  while (shown.size > SHOWN_MAX) {
    const old = shown.keys().next().value;
    const oldUrl = shown.get(old);
    shown.delete(old);
    if (oldUrl && !held(oldUrl)) {
      try { URL.revokeObjectURL(oldUrl); } catch { /* already gone */ }
    }
  }
  card.querySelector(".md-image-bar")?.remove();
  const img = el("img", { class: "md-image-img", alt: card.querySelector(".md-image-label").textContent, src: url, decoding: "async" });
  img.addEventListener("click", (e) => {
    e.stopPropagation();
    openViewer(url, img.alt, img);
  });
  card.querySelector(".md-image-img")?.remove();
  card.append(img);
  status(card, "shown", "");
}

function progress(card, done, size) {
  let bar = card.querySelector(".md-image-bar");
  if (!bar) {
    bar = el("span", { class: "md-image-bar", role: "progressbar", "aria-valuemin": "0", "aria-valuemax": "100" }, el("span", { class: "md-image-fill" }));
    card.append(bar);
  }
  const pct = size ? Math.min(100, Math.round((done / size) * 100)) : 0;
  bar.setAttribute("aria-valuenow", String(pct));
  bar.firstElementChild.style.transform = `scaleX(${pct / 100})`;
  card.querySelector(".md-image-status").textContent = `${sizeText(done)} / ${sizeText(size)}`;
}

async function fetchAll(card, ctx, args, meta) {
  status(card, "loading", "");
  progress(card, 0, meta.size);
  const parts = [];
  let got = 0;
  while (got < meta.size) {
    const c = await ctx.call({ ...args, offset: got, length: CHUNK }, true);
    if (c.size !== meta.size || c.mtime !== meta.mtime || c.offset !== got) throw new Error("图片在电脑上变了，重新点一下");
    const bytes = Uint8Array.from(atob(c.data || ""), (ch) => ch.charCodeAt(0));
    if (!bytes.length) throw new Error("没读到图片");
    parts.push(bytes);
    got += bytes.length;
    progress(card, got, meta.size);
  }
  return new Blob(parts, { type: meta.mime });
}

async function load(card, ctx, manual) {
  if (card.dataset.busy) return;
  const bubble = card.closest(".bubble[data-rowid]");
  if (!bubble) return;
  const args = { id: ctx.id, rowid: Number(bubble.dataset.rowid), path: card.dataset.src };
  const key = `${ctx.nodeId}|${ctx.host}|${ctx.id}|${args.rowid}|${args.path}`;
  if (shown.has(key)) return showBlob(card, key, shown.get(key));
  card.dataset.busy = "";
  try {
    const kept = await cacheGet(key);
    if (kept) return showBlob(card, key, URL.createObjectURL(kept));
    // a page opened on a conversation paints it before the node is there
    while (ctx.ready && !ctx.ready()) {
      if (!card.isConnected) return;
      await new Promise((r) => setTimeout(r, 500));
    }
    await slot(async () => {
      let meta = card._meta;
      if (!meta) {
        status(card, "probing", "");
        const threshold = autoMax();
        const thumbnail = !manual && ctx.host === "codex" && threshold && Number.isFinite(threshold) ? { thumbnail_above: threshold } : {};
        meta = card._meta = await ctx.call({ ...args, ...thumbnail, offset: 0, length: 0 }, manual);
      }
      if (!manual && meta.size > autoMax()) {
        if (meta.thumbnail && autoMax()) {
          card.append(el("img", { class: "md-image-img", alt: card.querySelector(".md-image-label").textContent, src: "data:image/jpeg;base64," + meta.thumbnail, decoding: "async" }));
          delete meta.thumbnail;
          status(card, "big", `${sizeText(meta.size)} · 点按加载原图`);
        } else {
          status(card, "big", `${sizeText(meta.size)} · 点按加载`);
        }
        return;
      }
      const blob = await fetchAll(card, ctx, args, meta);
      const url = URL.createObjectURL(blob);
      showBlob(card, key, url);
      cachePut(key, blob);
    });
  } catch (e) {
    card._meta = null;
    card.querySelector(".md-image-bar")?.remove();
    status(card, "error", errorText(e) || "图片读不到，点按重试");
    const raw = errorRawMuted(e);
    if (raw) card.querySelector(".md-image-status")?.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
  } finally {
    delete card.dataset.busy;
  }
}

async function openPreview(button, ctx) {
  const title = button.textContent || "HTML 预览";
  const label = el("h2", {}, title);
  const close = iconButton(el("button", { class: "btn", type: "button" }), "close", "关闭预览");
  const message = el("p", { class: "hint", role: "status" }, "正在加载预览…");
  const dialog = el("dialog", { class: "local-dialog file-preview", "aria-label": title }, el("header", {}, label, close), message);
  const frame = el("iframe", { title, sandbox: "allow-scripts", referrerpolicy: "no-referrer" });
  const dismiss = () => dialog.close();
  close.addEventListener("click", dismiss);
  window.addEventListener("hashchange", dismiss);
  document.body.append(dialog);
  dialog.showModal();
  let timer;
  const ready = event => {
    if (!dialog.open || !frame.contentWindow || event.source !== frame.contentWindow || event.origin !== "null" ||
        event.data !== "tether-preview-ready" || !event.ports[0]) return;
    window.removeEventListener("message", ready);
    clearTimeout(timer);
    event.ports[0].postMessage(content);
    event.ports[0].close();
    content = "";
    message.remove();
  };
  let content = "";
  dialog.addEventListener("close", () => {
    clearTimeout(timer);
    window.removeEventListener("hashchange", dismiss);
    window.removeEventListener("message", ready);
    dialog.remove();
  }, { once: true });
  try {
    const args = { id: ctx.id, rowid: Number(button.closest(".bubble").dataset.rowid), path: button.dataset.preview };
    const meta = await ctx.preview({ ...args, length: 0 });
    if (meta.mime !== "text/html" || !Number.isSafeInteger(meta.size) || meta.size <= 0 || meta.size > 25 << 20) throw new Error();
    const bytes = new Uint8Array(meta.size);
    for (let offset = 0; offset < meta.size;) {
      if (!dialog.open) return;
      const part = await ctx.preview({ ...args, offset, length: CHUNK });
      if (part.size !== meta.size || part.mtime !== meta.mtime || part.offset !== offset || part.mime !== meta.mime || !part.data) throw new Error();
      const chunk = Uint8Array.from(atob(part.data), ch => ch.charCodeAt(0));
      if (!chunk.length || chunk.length > CHUNK) throw new Error();
      bytes.set(chunk, offset);
      offset += chunk.length;
      message.textContent = `正在加载预览 · ${sizeText(offset)} / ${sizeText(meta.size)}`;
    }
    if (!dialog.open) return;
    content = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
    window.addEventListener("message", ready);
    timer = setTimeout(() => {
      window.removeEventListener("message", ready);
      frame.remove();
      message.textContent = "预览窗口加载失败，请刷新页面后重试。";
    }, 12000);
    frame.src = "/app/preview.html";
    dialog.append(frame);
  } catch (error) {
    if (!dialog.open) return;
    console.warn("[preview] HTML unavailable");
    message.textContent = error?.code === "unauthorized" ? "请在电脑上允许这台设备读取对话和预览 HTML。" :
      error?.code === "unsupported" ? "请更新电脑上的 Tether 后再试。" : "无法预览。请检查电脑上工作区或下载目录中的 HTML 文件是否仍在，且不超过 25 MB。";
  }
}

export function watchImages(thread, ctx) {
  const seen = typeof IntersectionObserver === "function"
    ? new IntersectionObserver((entries) => {
      for (const e of entries) {
        if (!e.isIntersecting) continue;
        seen.unobserve(e.target);
        load(e.target, ctx, false);
      }
    }, { rootMargin: "300px 0px" })
    : null;
  const wire = () => {
    for (const link of thread.querySelectorAll(".bubble.assistant[data-rowid] span.md-file[data-preview]")) {
      const button = el("button", { type: "button", class: "md-file", title: link.title, "data-preview": link.dataset.preview, "aria-haspopup": "dialog" }, link.textContent);
      button.addEventListener("click", () => openPreview(button, ctx));
      link.replaceWith(button);
    }
    for (const card of thread.querySelectorAll(".bubble[data-rowid] .md-image:not([data-wired])")) {
      card.dataset.wired = "";
      if (seen) seen.observe(card);
      else load(card, ctx, false);
    }
  };
  thread.addEventListener("click", (e) => {
    const card = e.target instanceof Element ? e.target.closest(".md-image[data-state=big], .md-image[data-state=error]") : null;
    if (card && thread.contains(card)) load(card, ctx, true);
  });
  thread.addEventListener("keydown", (e) => {
    if ((e.key === "Enter" || e.key === " ") && e.target instanceof Element && e.target.matches(".md-image[data-state=big], .md-image[data-state=error]")) {
      e.preventDefault();
      load(e.target, ctx, true);
    }
  });
  new MutationObserver(wire).observe(thread, { childList: true, subtree: true });
  wire();
}

// openViewer shows a picture over the page; a tap or Esc closes it.
function openViewer(url, alt, fromEl) {
  let closing = false;
  const close = () => {
    if (closing) return;
    closing = true;
    const finish = () => {
      view.remove();
      document.removeEventListener("keydown", key, true);
    };
    if (reduced() || !pic.animate) {
      finish();
      return;
    }
    const a = zoomFrom(pic, fromEl, true);
    const b = view.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 100, fill: "forwards" });
    const done = () => finish();
    Promise.all([a ? a.finished : Promise.resolve(), b.finished]).then(done, done);
  };
  const key = (e) => {
    if (e.key === "Escape") {
      e.preventDefault();
      close();
    }
  };
  const pic = el("img", { src: url, alt: alt || "" });
  const view = el("div", { class: "image-view", role: "dialog", "aria-label": alt || "图片", onclick: close }, pic);
  document.addEventListener("keydown", key, true);
  document.body.append(view);
  if (!reduced()) {
    zoomFrom(pic, fromEl, false);
    view.animate([{ opacity: 0 }, { opacity: 1 }], { duration: 150 });
  }
}
