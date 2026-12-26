//go:build uicheck

package node

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rsc.io/qr"
)

// The page's own camera reads a pairing code (spec: tether/pwa-scan-pair). The
// browser's camera is the fake one Chromium has for tests: it plays a video
// file, here a clip of a QR code drawn the way `tether pair` draws it (the
// same library, the same level and margin), dark on light or, as on a dark
// terminal, light on dark.

// qrClip writes a Y4M clip, the format the fake camera plays, of a QR code
// of text: 640 x 480, a few frames. A dark terminal shows the code inverted
// (the dark modules are the drawn ones, light on the terminal's dark).
func qrClip(t *testing.T, text string, inverted bool) string {
	t.Helper()
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		t.Fatal(err)
	}
	const w, h = 640, 480
	const quiet = 2 // modules of margin: what `tether pair` leaves
	modules := code.Size + 2*quiet
	scale := min(w, h) / modules
	if scale < 4 {
		t.Fatalf("a code of %d modules does not fit the clip", code.Size)
	}
	light, dark := byte(235), byte(16)
	background, ink := light, dark
	if inverted {
		background, ink = dark, light
	}
	luma := bytes.Repeat([]byte{background}, w*h)
	x0, y0 := (w-modules*scale)/2, (h-modules*scale)/2
	for my := 0; my < code.Size; my++ {
		for mx := 0; mx < code.Size; mx++ {
			if !code.Black(mx, my) {
				continue
			}
			for dy := 0; dy < scale; dy++ {
				row := (y0+(my+quiet)*scale+dy)*w + x0 + (mx+quiet)*scale
				for dx := 0; dx < scale; dx++ {
					luma[row+dx] = ink
				}
			}
		}
	}
	chroma := bytes.Repeat([]byte{128}, w*h/4)
	var clip bytes.Buffer
	fmt.Fprintf(&clip, "YUV4MPEG2 W%d H%d F10:1 Ip A1:1 C420jpeg\n", w, h)
	for range 5 {
		clip.WriteString("FRAME\n")
		clip.Write(luma)
		clip.Write(chroma)
		clip.Write(chroma)
	}
	path := filepath.Join(t.TempDir(), "code.y4m")
	if err := os.WriteFile(path, clip.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// cameraFlags make the browser's camera the clip, and allow it without asking.
func cameraFlags(clip string) []string {
	return []string{"--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream", "--use-file-for-fake-video-capture=" + clip}
}

// streamWatch runs before the page's own scripts and keeps every camera
// stream the page is given, to see them end.
const streamWatch = `window.__tetherStreams = [];
(() => {
  const media = navigator.mediaDevices;
  if (!media || !media.getUserMedia) return;
  const ask = media.getUserMedia.bind(media);
  media.getUserMedia = async (constraints) => {
    const stream = await ask(constraints);
    window.__tetherStreams.push(stream);
    return stream;
  };
})();`

// scanPage opens the relay's page in a browser whose camera plays clip (none:
// the browser has no camera).
func scanPage(t *testing.T, clip string) *cdpPage {
	t.Helper()
	var flags []string
	if clip != "" {
		flags = cameraFlags(clip)
	}
	p := launchBrowser(t, findBrowser(t), flags...).openPage(t)
	p.viewport(390, 844)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": streamWatch})
	return p
}

// cameraOff is true when every stream the page was given has ended.
const cameraOff = `window.__tetherStreams.length > 0 && window.__tetherStreams.every((s) => s.getTracks().every((t) => t.readyState === "ended"))`

// cachedURLs is every address the service worker's caches hold.
const cachedURLs = `(async () => { const urls = []; for (const k of await caches.keys()) for (const r of await (await caches.open(k)).keys()) urls.push(r.url); return urls; })()`

// cameraGate runs before the page's own scripts and, once the browser's answer
// about the camera is held (window.__tetherGate), keeps it from the page until
// the gate is let go (window.__tetherRelease). It counts the questions asked.
const cameraGate = `(() => {
  const media = navigator.mediaDevices;
  if (!media || !media.getUserMedia) return;
  const inner = media.getUserMedia.bind(media);
  window.__tetherGate = null;
  window.__tetherAsked = 0;
  media.getUserMedia = async (constraints) => {
    window.__tetherAsked++;
    if (window.__tetherGate) await window.__tetherGate;
    return inner(constraints);
  };
})();`

// decoderRequests is how many times the page fetched the decoder.
const decoderRequests = `performance.getEntriesByType("resource").filter((e) => e.name.includes("/vendor/jsqr-")).length`

func TestPWAScanReadsAPairingCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inverted bool
	}{{"dark on light", false}, {"light on dark, as on a dark terminal", true}} {
		t.Run(tc.name, func(t *testing.T) {
			rel, nodes := startRelayRig(t, "desk-a")
			a := nodes[0]
			link := issueRelayLink(t, a.n)
			p := scanPage(t, qrClip(t, link, tc.inverted))
			p.navigate("http://" + rel.addr + "/")
			p.until("pairing page with its scan button", `document.querySelector("#view h1")?.textContent === "配对这台设备" && !!document.getElementById("scan-pair")`, uiWait)

			if !tc.inverted {
				p.viewport(375, 667)
				p.screenshot(filepath.Join(screenshotDir(t), "scan-pair-page-375.png"), 375, 667)
				p.viewport(390, 844)
			}

			// the decoder is not part of the page's first screen, nor of what the worker installs with it
			var asked int
			p.evalInto(decoderRequests, &asked)
			if asked != 0 {
				t.Fatalf("the page fetched the decoder %d times before anyone scanned", asked)
			}
			p.until("the shell is in the worker's cache", `(async () => (await `+cachedURLs+`).some((u) => u.includes("/app/app.js")))()`, 3*uiWait)
			var kept []string
			p.evalInto(cachedURLs, &kept)
			for _, u := range kept {
				if strings.Contains(u, "/vendor/jsqr-") {
					t.Fatalf("the worker installed the decoder with the shell: %s", u)
				}
			}

			p.click("scan", "#scan-pair", "")
			p.until("the camera is open", `!!document.querySelector("dialog.scan-dialog[open] video")`, uiWait)
			confirmPairing(t, p, a, true) // the code was read: the confirmation page, its fingerprint, the pairing
			p.evalInto(decoderRequests, &asked)
			if asked != 1 {
				t.Errorf("the decoder was fetched %d times, want once", asked)
			}
			p.until("the camera is off", cameraOff, uiWait)
			p.until("no dialog left", `!document.querySelector("dialog")`, uiWait)
			p.until("the decoder is kept once it was fetched", `(async () => (await `+cachedURLs+`).some((u) => u.includes("/vendor/jsqr-")))()`, uiWait)
			var csp []string
			p.evalInto(`window.__tetherCSP || []`, &csp)
			if len(csp) > 0 {
				t.Fatalf("CSP violations: %q", csp)
			}
			p.clean("scan " + tc.name)
		})
	}
}

func TestPWAScanOnlyTakesPairingCodes(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	link := issueRelayLink(t, a.n)
	p := scanPage(t, qrClip(t, "https://example.com/not-tether?x=1", false))
	page := "http://" + rel.addr + "/"
	p.navigate(page)
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	p.fill("a link already pasted", "#pair-link", link)
	p.click("scan", "#scan-pair", "")
	p.until("the camera is open", `!!document.querySelector("dialog.scan-dialog[open] video")`, uiWait)
	p.until("a note that the code is not ours", `document.querySelector(".scan-note")?.textContent === "这不是 tether 的配对二维码"`, 3*uiWait)
	// still looking, still on the pairing page, nothing paired, nothing asked of the node
	var state struct {
		Hash   string
		Open   bool
		Videos int
	}
	p.evalInto(`({ hash: location.hash, open: !!document.querySelector("dialog.scan-dialog[open]"), videos: document.querySelectorAll("video").length })`, &state)
	if !state.Open || state.Videos != 1 || strings.Contains(state.Hash, "pair") {
		t.Fatalf("after a code that is not ours: %+v", state)
	}
	if got := len(a.n.rem.roster.List()); got != 0 {
		t.Fatalf("a device was paired by a code that is not tether's: %d", got)
	}
	for _, size := range [][2]int{{320, 568}, {375, 667}, {414, 896}, {768, 1024}} {
		p.viewport(size[0], size[1])
		for _, issue := range p.layout(size[0]) {
			t.Errorf("the camera at %d px: %s", size[0], issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("scan-camera-%d.png", size[0])), size[0], size[1])
	}
	p.viewport(390, 844)

	// Cancel: the camera goes, the page is as it was, what was pasted is still there
	p.click("cancel", ".scan-cancel", "取消")
	p.until("closed, camera off", `!document.querySelector("dialog") && `+cameraOff, uiWait)
	p.until("the pasted link is still there", `document.getElementById("pair-link").value.includes("#pair=")`, uiWait)
	p.until("the button works again", `!document.getElementById("scan-pair").disabled`, uiWait)

	// the page going out of view puts the camera away too
	p.click("scan again", "#scan-pair", "")
	p.until("open again", `!!document.querySelector("dialog.scan-dialog[open]")`, uiWait)
	p.eval(`(Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" }), document.dispatchEvent(new Event("visibilitychange")), true)`)
	p.until("closed when hidden", `!document.querySelector("dialog") && `+cameraOff, uiWait)
	p.eval(`(delete document.visibilityState, true)`)

	// so does leaving for another address
	p.click("scan a third time", "#scan-pair", "")
	p.until("open a third time", `!!document.querySelector("dialog.scan-dialog[open]")`, uiWait)
	p.eval(`(location.hash = "#/tools", true)`)
	p.until("closed on a route change", `!document.querySelector("dialog") && `+cameraOff, uiWait)
	p.clean("scan cancels")
}

func TestPWAScanWithoutACamera(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := scanPage(t, "") // a browser with no camera and nobody to ask
	p.navigate("http://" + rel.addr + "/")
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	p.click("scan", "#scan-pair", "")
	p.until("the camera's trouble is said on the page", `((e) => e.textContent.includes("粘贴"))(document.getElementById("scan-error"))`, uiWait)
	p.until("no empty dialog", `!document.querySelector("dialog") && !document.getElementById("scan-pair").disabled`, uiWait)
	// pasting works as before
	link := issueRelayLink(t, a.n)
	p.fill("paste", "#pair-link", link)
	p.click("continue", "#view button[type=submit]", "继续")
	confirmPairing(t, p, a, true)
	p.forgive("NotFoundError")
	p.clean("scan without a camera")
}

func TestPWAScanIsNotOfferedInTheShell(t *testing.T) {
	rel, _ := startRelayRig(t, "desk-a")
	p := scanPage(t, "")
	p.navigate("http://" + rel.addr + "/")
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	// the shell marks the page's <html> before the page runs; the page asks at each render
	p.eval(`(document.documentElement.setAttribute("data-tether-shell", "{}"), location.hash = "#/", location.hash = "#/pair", true)`)
	p.until("the page's own scan button is gone", `!document.getElementById("scan-pair") && !!document.getElementById("pair-link")`, uiWait)
	p.clean("scan in the shell")
}

func TestPWAScanDecoderFailureStopsTheCamera(t *testing.T) {
	rel, _ := startRelayRig(t, "desk-a")
	p := scanPage(t, qrClip(t, "https://example.com/x", false))
	// the decoder cannot be had: blocked at the network, and the service worker's cache skipped
	p.call("Network.enable", nil)
	p.call("Network.setBypassServiceWorker", map[string]any{"bypass": true})
	p.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*jsQR.js*"}})
	p.navigate("http://" + rel.addr + "/")
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	p.click("scan", "#scan-pair", "")
	// the camera was opened alongside the decoder: it must not be left running
	p.until("the trouble is said, with the way out", `((e) => e.textContent.includes("没能打开") && e.textContent.includes("粘贴"))(document.getElementById("scan-error"))`, uiWait)
	p.until("camera off, no dialog, button usable", cameraOff+` && !document.querySelector("dialog") && !document.getElementById("scan-pair").disabled`, uiWait)
	p.forgive("ERR_BLOCKED_BY_CLIENT")
	p.forgive("jsQR")
	p.clean("scan without its decoder")
}

// The browser's question about the camera can stay open while the person goes
// on: a second look is not started from a button the page drew again, and the
// camera that is given at last is let go when the person is elsewhere.
func TestPWAScanWhileTheBrowserAsksAboutTheCamera(t *testing.T) {
	rel, _ := startRelayRig(t, "desk-a")
	p := scanPage(t, qrClip(t, "https://example.com/x", false))
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": cameraGate})
	p.navigate("http://" + rel.addr + "/")
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	p.eval(`(window.__tetherGate = new Promise((resolve) => { window.__tetherRelease = resolve; }), true)`)
	p.click("scan", "#scan-pair", "")
	p.until("the browser is asked", `window.__tetherAsked === 1`, uiWait)

	// a button drawn again while the question is open (not disabled) does not start another
	p.eval(`(document.getElementById("scan-pair").disabled = false, document.getElementById("scan-pair").click(), true)`)
	time.Sleep(300 * time.Millisecond)
	var asked int
	p.evalInto(`window.__tetherAsked`, &asked)
	if asked != 1 {
		t.Fatalf("the browser was asked about the camera %d times, want 1", asked)
	}

	// the person goes elsewhere; the camera that comes after is given back at once
	p.eval(`(location.hash = "#/tools", true)`)
	p.eval(`(window.__tetherRelease(), true)`)
	p.until("the camera is off and nothing is shown", `!document.querySelector("dialog") && `+cameraOff, uiWait)
	p.clean("scan while the browser asks")
}

// A browser that cannot show the dialog does not leave the camera on behind nothing.
func TestPWAScanDialogThatCannotOpenStopsTheCamera(t *testing.T) {
	rel, _ := startRelayRig(t, "desk-a")
	p := scanPage(t, qrClip(t, "https://example.com/x", false))
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `HTMLDialogElement.prototype.showModal = function () { throw new DOMException("not now", "InvalidStateError"); };`})
	p.navigate("http://" + rel.addr + "/")
	p.until("pairing page", `!!document.getElementById("scan-pair")`, uiWait)
	p.click("scan", "#scan-pair", "")
	p.until("the trouble is said, with the way out", `((e) => e.textContent.includes("没能打开") && e.textContent.includes("粘贴"))(document.getElementById("scan-error"))`, uiWait)
	p.until("camera off, no dialog, button usable", cameraOff+` && !document.querySelector("dialog") && !document.getElementById("scan-pair").disabled`, uiWait)
	p.clean("scan with a dialog that cannot open")
}
