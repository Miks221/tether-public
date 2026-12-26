// Scanning a pairing code with the phone's camera, in the page itself: a
// home-screen app shares no storage with Safari, so a code read by the
// system camera would open the pairing page in the wrong place. The
// picture goes from the camera to a <video>, and from it to one canvas in
// memory that jsQR reads; nothing of it is kept or sent. jsQR (the 1.4.0
// release, vendor/jsqr-1.4.0) is loaded when the first scan starts, from the
// page's own origin under the shell's version, so it comes from the service
// worker's cache and the page's CSP stays as it is (a camera stream is
// played through srcObject, which media-src does not govern).
//
// Safari on iOS has no usable BarcodeDetector (off by default from 17.0 on),
// so there is one way to read a code, jsQR, on every browser.

import { el } from "./dom.js";

export const MAX_SIDE = 960; // the longer side of a frame handed to the decoder
const INTERVAL = 150; // ms between two looks at the camera
const NOTE_MS = 3500; // how long a note about a code that is not ours stays
const SLOW_MS = 20000; // without a code this long, say how to help

const WAITING = "把相机对准电脑终端里的二维码";

// CameraError is a camera that could not be used; kind says why: insecure
// (not an https page), unsupported (no camera interface), denied, none (no
// camera), busy (another app has it), other.
export class CameraError extends Error {
  constructor(kind, message) {
    super(message || kind);
    this.name = "CameraError";
    this.kind = kind;
  }
}

// cameraKind says which kind of failure an error is: one of getUserMedia's
// (by its name) or a CameraError.
export function cameraKind(err) {
  if (err instanceof CameraError) return err.kind;
  switch (err && err.name) {
    case "NotAllowedError":
    case "SecurityError":
    case "PermissionDeniedError":
      return "denied";
    case "NotFoundError":
    case "OverconstrainedError":
    case "DevicesNotFoundError":
      return "none";
    case "NotReadableError":
    case "AbortError":
    case "TrackStartError":
      return "busy";
    default:
      return "other";
  }
}

const TEXT = {
  insecure: "相机只能在 https 页面里用：请从 tether 的 https 地址打开页面，或把配对链接粘贴到下面。",
  unsupported: "这个浏览器不能在页面里用相机：请把配对链接粘贴到下面。",
  denied: "没有相机权限：在系统设置里允许 tether（或 Safari）使用相机，再点一次；也可以把配对链接粘贴到下面。",
  none: "没有找到可用的相机：请把配对链接粘贴到下面。",
  busy: "相机正被别的应用占用：关掉它再点一次；也可以把配对链接粘贴到下面。",
  other: "相机没能打开：再点一次，或把配对链接粘贴到下面。",
};

// cameraErrorText is what to tell a person whose camera did not open.
export function cameraErrorText(err) {
  return TEXT[cameraKind(err)];
}

// pairingLinkOnly makes the judge a scan uses out of the page's parser of
// pairing links (relay.js parsePairLink): a text is accepted when the
// parser takes it. Whether the link has expired is for the confirmation
// page to say.
export function pairingLinkOnly(parse) {
  return (text) => {
    try {
      parse(text);
      return true;
    } catch {
      return false;
    }
  };
}

// frameSize is the size a frame of the camera's w x h is drawn at for
// decoding: its longer side at most MAX_SIDE, never larger than it is; 0 x 0
// while the camera has no picture yet.
export function frameSize(w, h) {
  if (!(w > 0) || !(h > 0)) return [0, 0];
  const k = Math.min(1, MAX_SIDE / Math.max(w, h));
  return [Math.max(1, Math.round(w * k)), Math.max(1, Math.round(h * k))];
}

let decoder = null;

// loadDecoder brings jsQR in once. The file sets the global jsQR (it is a
// script that exports nothing), at the address the shell's own files carry.
function loadDecoder() {
  decoder ||= (async () => {
    const url = new URL("./vendor/jsqr-1.4.0/jsQR.js", import.meta.url);
    url.search = new URL(import.meta.url).search;
    await import(url.href);
    if (typeof globalThis.jsQR !== "function") throw new CameraError("other", "decoder missing");
    return globalThis.jsQR;
  })().catch((err) => {
    decoder = null; // the next scan tries again
    throw err instanceof CameraError ? err : new CameraError("other", "decoder not loaded");
  });
  return decoder;
}

// openCamera asks for the back camera at a size a code can be read at, and
// for any camera when that is more than there is.
async function openCamera() {
  if (!window.isSecureContext) throw new CameraError("insecure");
  const media = navigator.mediaDevices;
  if (!media || !media.getUserMedia) throw new CameraError("unsupported");
  try {
    return await media.getUserMedia({ audio: false, video: { facingMode: { ideal: "environment" }, width: { ideal: 1280 }, height: { ideal: 720 } } });
  } catch (err) {
    if (err && err.name === "OverconstrainedError") return media.getUserMedia({ audio: false, video: true });
    throw err;
  }
}

function stopStream(stream) {
  for (const track of stream.getTracks()) track.stop();
}

// scanForLink opens the camera full screen and looks until it reads a text
// that accepts(text) takes, which it returns; a code that is not accepted
// only gets a note, and the looking goes on. It returns null when the person
// cancels (Cancel, Escape) or the page goes away from view or to another
// address, and throws a CameraError (or the browser's own error: see
// cameraErrorText) when there is no camera to look through. The camera is
// stopped on every way out.
export async function scanForLink(accepts) {
  // one scan at a time: a button the page drew again while the browser was asking about the camera must not open a second one
  if (scanning) return null;
  scanning = true;
  try {
    return await scan(accepts);
  } finally {
    scanning = false;
  }
}

let scanning = false;

async function scan(accepts) {
  if (document.querySelector("dialog[open]")) return null;
  const where = location.hash;
  // the camera first: asked for in the tap that came here
  const [cam, dec] = await Promise.allSettled([openCamera(), loadDecoder()]);
  if (location.hash !== where || document.visibilityState === "hidden") {
    // the person went elsewhere while the browser asked about the camera
    if (cam.status === "fulfilled") stopStream(cam.value);
    return null;
  }
  if (cam.status !== "fulfilled" || dec.status !== "fulfilled") {
    if (cam.status === "fulfilled") stopStream(cam.value);
    throw cam.status === "rejected" ? cam.reason : dec.reason; // the camera's trouble is the one a person can act on
  }
  const stream = cam.value;
  const jsQR = dec.value;

  const video = el("video", { class: "scan-video", playsinline: "", "webkit-playsinline": "", muted: "", autoplay: "", "aria-hidden": "true" });
  video.muted = true; // the attribute alone is not always taken for it
  video.srcObject = stream;
  const note = el("p", { class: "scan-note", role: "status", "aria-live": "polite" }, WAITING);
  const cancel = el("button", { class: "btn scan-cancel", type: "button" }, "取消");
  const dialog = el("dialog", { class: "scan-dialog", "aria-label": "扫描配对二维码" }, video, el("div", { class: "scan-frame", "aria-hidden": "true" }), note, cancel);
  try {
    document.body.append(dialog);
    dialog.showModal();
  } catch {
    stopStream(stream); // a browser that cannot show the dialog: the camera must not stay on behind nothing
    dialog.remove();
    throw new CameraError("other", "dialog not shown");
  }
  cancel.focus({ preventScroll: true });
  // iOS plays a video that is in the page and shown, and only then
  video.play().catch(() => {});

  const canvas = document.createElement("canvas");
  const ctx = canvas.getContext("2d", { willReadFrequently: true });

  return new Promise((resolve) => {
    let finished = false;
    let looking = 0;
    let noteTimer = 0;
    let last = "";
    const say = (text, ms) => {
      note.textContent = text;
      clearTimeout(noteTimer);
      if (ms) noteTimer = setTimeout(() => (note.textContent = WAITING), ms);
    };
    const slow = setTimeout(() => say("还没扫到：靠近些，让二维码占满框，避开反光"), SLOW_MS);
    const finish = (value) => {
      if (finished) return;
      finished = true;
      clearTimeout(looking);
      clearTimeout(noteTimer);
      clearTimeout(slow);
      document.removeEventListener("visibilitychange", away);
      window.removeEventListener("hashchange", leave);
      stopStream(stream);
      video.srcObject = null;
      dialog.remove();
      resolve(value);
    };
    const away = () => {
      if (document.visibilityState === "hidden") finish(null);
    };
    const leave = () => finish(null);
    document.addEventListener("visibilitychange", away);
    window.addEventListener("hashchange", leave);
    cancel.addEventListener("click", () => finish(null));
    dialog.addEventListener("cancel", (event) => {
      event.preventDefault(); // Escape: the dialog goes through finish, with the camera
      finish(null);
    });

    const look = () => {
      if (finished) return;
      const [w, h] = frameSize(video.videoWidth, video.videoHeight);
      if (w > 0 && video.readyState >= 2) {
        canvas.width = w;
        canvas.height = h;
        ctx.drawImage(video, 0, 0, w, h);
        const picture = ctx.getImageData(0, 0, w, h);
        // a dark terminal draws the code light on dark: look both ways
        const code = jsQR(picture.data, w, h, { inversionAttempts: "attemptBoth" });
        if (code && code.data) {
          if (accepts(code.data)) {
            finish(code.data);
            return;
          }
          if (code.data !== last) {
            last = code.data;
            say("这不是 tether 的配对二维码", NOTE_MS);
          }
        }
      }
      looking = setTimeout(look, INTERVAL);
    };
    looking = setTimeout(look, 0);
  });
}
