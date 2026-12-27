// Pictures a message carries. The composer's attach button picks them (png,
// jpg, gif, webp; a HEIC is turned into a JPEG in the browser when it can
// be, else refused), each goes to the node in chunks over
// conversation.attach, and the send names their ids (attachments). Nothing
// of them is kept: not in drafts, not in the cache; a thumbnail is a blob:
// URL of the picked file, given back when it goes.

import { el, uiIcon } from "./dom.js";
import { errorRawMuted, errorText } from "./hosts.js";

export const WARN_KEY = "tether.ui.attach-warn";
export const WARN_CHOICES = [2, 5, 10, 25, 50, 100]; // MB
const WARN_DEFAULT = 10;
const MB = 1024 * 1024;
export const MAX_PICTURES = 8;
const FALLBACK_CHUNK = 512 * 1024;

const TYPES = { "image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp" };
const EXTS = { png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif", webp: "image/webp" };

// warnMB is the size past which a picture asks before it is uploaded.
export function warnMB() {
  try {
    const n = Number(localStorage.getItem(WARN_KEY));
    return WARN_CHOICES.includes(n) ? n : WARN_DEFAULT;
  } catch {
    return WARN_DEFAULT;
  }
}

export function nextWarnMB() {
  const n = WARN_CHOICES[(WARN_CHOICES.indexOf(warnMB()) + 1) % WARN_CHOICES.length];
  try {
    localStorage.setItem(WARN_KEY, String(n));
  } catch {
    // the choice still holds for this page
  }
  return n;
}

export function sizeText(bytes) {
  const mb = bytes / MB;
  if (mb >= 10) return `${Math.round(mb)} MB`;
  if (mb >= 0.1) return `${mb.toFixed(1)} MB`;
  return `${Math.max(1, Math.round(bytes / 1024))} KB`;
}

// pictureType is what the node takes a file as, by its type or else its
// name; heic for a HEIC/HEIF, null for anything else.
function pictureType(file) {
  const type = String(file.type || "").toLowerCase();
  const ext = (/\.([a-z0-9]+)$/i.exec(file.name || "") || [])[1]?.toLowerCase() || "";
  if (/^image\/hei[cf]/.test(type) || ext === "heic" || ext === "heif") return { heic: true };
  if (TYPES[type]) return { ext: TYPES[type], mime: type };
  if (!type && EXTS[ext]) return { ext: ext === "jpeg" ? "jpg" : ext, mime: EXTS[ext] };
  return null;
}

// toJPEG redraws a picture the browser can decode (a HEIC on iOS) as a JPEG.
async function toJPEG(file) {
  const bitmap = await createImageBitmap(file);
  const canvas = document.createElement("canvas");
  canvas.width = bitmap.width;
  canvas.height = bitmap.height;
  canvas.getContext("2d").drawImage(bitmap, 0, 0);
  bitmap.close?.();
  const blob = await new Promise((resolve) => canvas.toBlob(resolve, "image/jpeg", 0.9));
  if (!blob) throw new Error("no jpeg");
  const name = String(file.name || "picture").replace(/\.[^.]*$/, "") + ".jpg";
  return new File([blob], name, { type: "image/jpeg" });
}

// SHA-256 in steps, so a large picture is hashed a slice at a time and a
// page served over plain http (no crypto.subtle) can hash it too.
const K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5, 0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3,
  0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174, 0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967, 0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13,
  0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208,
  0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

export class Sha256 {
  constructor() {
    this.h = new Uint32Array([0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]);
    this.buf = new Uint8Array(64);
    this.w = new Uint32Array(64);
    this.n = 0;
    this.len = 0;
  }

  update(data) {
    let i = 0;
    this.len += data.length;
    if (this.n) {
      while (this.n < 64 && i < data.length) this.buf[this.n++] = data[i++];
      if (this.n < 64) return;
      this.block(this.buf, 0);
      this.n = 0;
    }
    for (; i + 64 <= data.length; i += 64) this.block(data, i);
    while (i < data.length) this.buf[this.n++] = data[i++];
  }

  block(d, o) {
    const w = this.w;
    for (let t = 0; t < 16; t++) w[t] = (d[o + 4 * t] << 24) | (d[o + 4 * t + 1] << 16) | (d[o + 4 * t + 2] << 8) | d[o + 4 * t + 3];
    for (let t = 16; t < 64; t++) {
      const x = w[t - 15];
      const y = w[t - 2];
      const s0 = ((x >>> 7) | (x << 25)) ^ ((x >>> 18) | (x << 14)) ^ (x >>> 3);
      const s1 = ((y >>> 17) | (y << 15)) ^ ((y >>> 19) | (y << 13)) ^ (y >>> 10);
      w[t] = (w[t - 16] + s0 + w[t - 7] + s1) | 0;
    }
    const H = this.h;
    let a = H[0], b = H[1], c = H[2], dd = H[3], e = H[4], f = H[5], g = H[6], h = H[7];
    for (let t = 0; t < 64; t++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const t1 = (h + S1 + ((e & f) ^ (~e & g)) + K[t] + w[t]) | 0;
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const t2 = (S0 + ((a & b) ^ (a & c) ^ (b & c))) | 0;
      h = g;
      g = f;
      f = e;
      e = (dd + t1) | 0;
      dd = c;
      c = b;
      b = a;
      a = (t1 + t2) | 0;
    }
    H[0] += a;
    H[1] += b;
    H[2] += c;
    H[3] += dd;
    H[4] += e;
    H[5] += f;
    H[6] += g;
    H[7] += h;
  }

  hex() {
    const bits = this.len * 8;
    const pad = new Uint8Array(((this.n < 56 ? 56 : 120) - this.n) + 8);
    pad[0] = 0x80;
    const hi = Math.floor(bits / 2 ** 32);
    const lo = bits >>> 0;
    pad.set([hi >>> 24, (hi >>> 16) & 255, (hi >>> 8) & 255, hi & 255, lo >>> 24, (lo >>> 16) & 255, (lo >>> 8) & 255, lo & 255], pad.length - 8);
    this.update(pad);
    return [...this.h].map((x) => x.toString(16).padStart(8, "0")).join("");
  }
}

function base64(bytes) {
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

async function hashFile(file, step) {
  const sum = new Sha256();
  for (let off = 0; off < file.size; off += step) sum.update(new Uint8Array(await file.slice(off, off + step).arrayBuffer()));
  return sum.hex();
}

// attachments is the composer's pictures for one conversation of host:
// the button and hidden input that pick them, the strip of thumbnails over
// the input (each with its progress and a remove button), and what a send
// needs. call(args) is conversation.attach for this device; cap() the
// node's largest picture (0 when the node has not said); confirm(message)
// asks before a picture past the reminder size; tell(text) says why one
// was not taken; changed() runs whenever uploads start, finish or go.
export function attachments({ host, conversation, call, cap, confirm, tell, changed }) {
  const items = [];
  const input = el("input", { type: "file", accept: "image/*", multiple: true, hidden: true, id: "attach-input", tabindex: "-1" });
  const button = el("button", { class: "btn attach-button icon-button", type: "button", id: "attach", "aria-label": "添加图片", title: "添加图片" }, uiIcon("image"));
  const strip = el("div", { class: "attach-strip", id: "attach-strip", role: "list", "aria-label": "要发的图片", hidden: true });
  let gone = false;
  const paint = () => {
    strip.hidden = items.length === 0;
    changed?.();
  };
  button.addEventListener("click", () => input.click());
  input.addEventListener("change", () => {
    const files = [...(input.files || [])];
    input.value = "";
    void pick(files);
  });

  async function pick(files) {
    for (const picked of files) {
      if (items.length >= MAX_PICTURES) {
        tell(`一条消息最多 ${MAX_PICTURES} 张图片`);
        return;
      }
      let file = picked;
      let kind = pictureType(file);
      if (kind?.heic) {
        try {
          file = await toJPEG(file);
          kind = { ext: "jpg", mime: "image/jpeg" };
        } catch {
          tell("这张 HEIC 图片在浏览器里转不成 JPEG：先在相册里导出为 JPEG 再选");
          continue;
        }
      }
      if (!kind) {
        tell("只能发 PNG、JPG、GIF、WebP 图片");
        continue;
      }
      const max = cap();
      if (max > 0 && file.size > max) {
        tell(`这张图 ${sizeText(file.size)}，超过电脑能收的 ${sizeText(max)}`);
        continue;
      }
      if (file.size === 0) continue;
      const warn = warnMB();
      if (file.size > warn * MB && !(await confirm(`这张图 ${sizeText(file.size)}，超过提醒值 ${warn} MB，仍要上传？`))) continue;
      if (gone) return;
      add(file, kind);
    }
  }

  function add(file, kind) {
    const url = URL.createObjectURL(file);
    const bar = el("span", { class: "attach-bar" });
    bar.style.setProperty("--done", "0%"); // through the CSSOM: the CSP has no inline styles
    const remove = el("button", { class: "attach-remove", type: "button", "aria-label": "去掉这张图片", title: "去掉" }, uiIcon("close"));
    const thumb = el("img", { src: url, alt: "", decoding: "async" });
    const node = el("div", { class: "attach-item", role: "listitem", "data-state": "uploading", title: sizeText(file.size) }, thumb, bar, remove);
    const item = { file, ext: kind.ext, mime: kind.mime, url, node, bar, state: "uploading", id: "", uploadId: "", done: 0 };
    items.push(item);
    strip.append(node);
    remove.addEventListener("click", () => drop(item, true));
    node.addEventListener("click", (e) => {
      if (item.state === "failed" && !remove.contains(e.target)) void upload(item);
    });
    paint();
    void upload(item);
  }

  function show(item, state) {
    item.state = state;
    item.node.dataset.state = state;
    item.bar.style.setProperty("--done", `${Math.round((item.done / Math.max(1, item.file.size)) * 100)}%`);
    item.node.setAttribute("aria-label", state === "uploading" ? `正在上传 ${Math.round((item.done / Math.max(1, item.file.size)) * 100)}%` : state === "failed" ? "上传失败，点按重试" : "已上传");
    changed?.();
  }

  async function upload(item) {
    item.done = 0;
    show(item, "uploading");
    try {
      const sum = await hashFile(item.file, FALLBACK_CHUNK);
      if (!items.includes(item)) return;
      const opened = await call({ host, conversation, name_ext: item.ext, mime: item.mime, size: item.file.size, sha256: sum });
      item.uploadId = opened.upload_id;
      const step = Number(opened.chunk) > 0 ? Number(opened.chunk) : FALLBACK_CHUNK;
      let last = null;
      for (let off = 0; off < item.file.size; off += step) {
        if (!items.includes(item)) return;
        const data = base64(new Uint8Array(await item.file.slice(off, off + step).arrayBuffer()));
        last = await call({ upload_id: item.uploadId, offset: off, data });
        item.done = Math.min(item.file.size, off + step);
        show(item, "uploading");
      }
      if (!last || last.attachment_id !== item.uploadId) throw new Error("上传没有完成");
      item.id = last.attachment_id;
      show(item, "done");
    } catch (e) {
      if (!items.includes(item)) return;
      show(item, "failed");
      tell(errorText(e) || "图片没传上去", errorRawMuted(e));
    }
  }

  // drop takes a picture out of the message; told: the node forgets it too.
  function drop(item, told) {
    const i = items.indexOf(item);
    if (i < 0) return;
    items.splice(i, 1);
    item.node.remove();
    URL.revokeObjectURL(item.url);
    if (told && item.uploadId) void call({ upload_id: item.uploadId, cancel: true }).catch(() => {});
    paint();
  }

  return {
    button,
    input,
    strip,
    // pick is the way in for a test or a drop of files
    pick,
    count: () => items.length,
    uploading: () => items.some((it) => it.state === "uploading"),
    failed: () => items.some((it) => it.state === "failed"),
    ids: () => items.filter((it) => it.state === "done").map((it) => it.id),
    sent(ids) {
      for (const item of [...items]) if (ids.includes(item.id)) drop(item, false);
    },
    // clear empties the strip once a send has taken the pictures (the node
    // keeps them for the message), or when the view goes (leaving: the node
    // forgets the ones never sent)
    clear(leaving = false) {
      for (const it of [...items]) drop(it, leaving);
      if (leaving) gone = true;
    },
  };
}
