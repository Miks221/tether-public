//go:build uicheck

package node

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPWAAttachPictures: in a Cursor conversation whose agent window takes
// pictures, the composer's attach button picks one; a picture past this
// device's reminder size asks first and may go on; it uploads in chunks with
// a progress bar while the send waits; the send names its attachment id and
// Cursor's window gets its path and size. A HEIC the browser cannot turn into
// a JPEG is refused at the pick. The page's SHA-256 matches Go's.
func TestPWAAttachPictures(t *testing.T) {
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "submit" {
			return map[string]any{"sent": true}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Images: true})
	waitFor(t, time.Second, func() bool { return n.br.list()[0].snapshot().Images })
	n.SetHistory(newUIHistory())
	var head bytes.Buffer
	if err := png.Encode(&head, image.NewRGBA(image.Rect(0, 0, 6, 5))); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)

	// the page's SHA-256, a slice at a time, is Go's
	var sums []string
	p.evalInto(`(async () => {
		const { Sha256 } = await import(new URL("app/attach.js", location.href).href);
		const out = [];
		for (const n of [0, 1, 55, 56, 63, 64, 65, 119, 120, 1000, 70000]) {
			const b = new Uint8Array(n);
			for (let i = 0; i < n; i++) b[i] = (i * 31 + 7) & 255;
			const s = new Sha256();
			for (let i = 0; i < n; i += 37) s.update(b.subarray(i, Math.min(n, i + 37)));
			out.push(s.hex());
		}
		return out;
	})()`, &sums)
	for i, size := range []int{0, 1, 55, 56, 63, 64, 65, 119, 120, 1000, 70000} {
		b := make([]byte, size)
		for j := range b {
			b[j] = byte(j*31 + 7)
		}
		want := sha256.Sum256(b)
		if i >= len(sums) || sums[i] != hex.EncodeToString(want[:]) {
			t.Fatalf("sha256 of %d bytes: page %v", size, sums)
		}
	}

	p.click("open", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("conversation", `location.hash === "#/c/c-alpha" && document.getElementById("thread")?.dataset.loaded === "true"`, uiWait)
	p.until("the attach button, left of the row", `(() => {
		const b = document.getElementById("attach"), row = b?.parentElement, send = document.querySelector("#view .send-button");
		return b && !b.hidden && b.getClientRects().length > 0 && row.firstElementChild === b && b.getBoundingClientRect().left < send.getBoundingClientRect().left && document.getElementById("attach-strip").hidden;
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("composer layout: %s", issues)
	}

	pick := func(name, typ, b64 string, pad int) {
		p.eval(`(() => {
			const head = Uint8Array.from(atob(` + jsonString(b64) + `), (c) => c.charCodeAt(0));
			const body = new Uint8Array(head.length + ` + jsonInt(pad) + `);
			body.set(head);
			for (let i = head.length; i < body.length; i++) body[i] = (i * 7) & 255;
			const dt = new DataTransfer();
			dt.items.add(new File([body], ` + jsonString(name) + `, { type: ` + jsonString(typ) + ` }));
			const input = document.getElementById("attach-input");
			input.files = dt.files;
			input.dispatchEvent(new Event("change", { bubbles: true }));
			return true;
		})()`)
	}

	// a HEIC the browser cannot decode is refused at the pick
	pick("photo.heic", "image/heic", base64.StdEncoding.EncodeToString([]byte("not really a heic")), 0)
	p.until("the HEIC is refused", `document.getElementById("toast")?.textContent.includes("转不成 JPEG") && document.getElementById("attach-strip").hidden`, uiWait)

	// past the reminder size: asked first, then uploaded in chunks while the send waits
	p.eval(`(() => {
		localStorage.setItem("tether.ui.attach-warn", "2");
		window.__bars = new Set(); window.__waited = false;
		new MutationObserver(() => {
			const bar = document.querySelector(".attach-bar");
			if (bar) window.__bars.add(bar.style.getPropertyValue("--done"));
			if (document.querySelector("#view .send-button[data-uploading]")) window.__waited = true;
		}).observe(document.getElementById("view"), { subtree: true, attributes: true, childList: true });
		return true;
	})()`)
	pick("shot.png", "image/png", base64.StdEncoding.EncodeToString(head.Bytes()), 5<<19)
	p.until("the reminder", `document.querySelector("dialog[open] #confirm-message")?.textContent === "这张图 2.5 MB，超过提醒值 2 MB，仍要上传？"`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("reminder layout: %s", issues)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "attach-warn-390.png"), 390, 844)
	p.click("go on", "dialog[open] .btn.primary", "继续上传")
	p.until("a thumbnail with its progress", `document.querySelector("#attach-strip .attach-item img")?.src.startsWith("blob:")`, uiWait)
	defer func() {
		if t.Failed() {
			t.Logf("item %s; node log tail %s", p.eval(`JSON.stringify([...document.querySelectorAll(".attach-item")].map((e) => [e.dataset.state, e.getAttribute("aria-label")]))`), tail(logs.String(), 1500))
		}
	}()
	p.until("uploaded or failed", `["done", "failed"].includes(document.querySelector("#attach-strip .attach-item")?.dataset.state)`, 3*uiWait)
	if got := string(p.eval(`document.querySelector("#attach-strip .attach-item").dataset.state`)); got != `"done"` {
		t.Fatalf("upload %s: %s", got, p.eval(`document.getElementById("toast").textContent`))
	}
	p.until("the bar moved and the send waited", `window.__bars.size > 2 && window.__waited && !document.querySelector("#view .send-button[data-uploading]")`, uiWait)
	if got := strings.Count(logs.String(), "picture uploaded"); got != 1 {
		t.Fatalf("uploads logged %d", got)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "attach-390.png"), 390, 844)

	p.fill("text", "#msg", "看这张")
	p.click("send", "#view .send-button", "发送")
	p.until("the strip empties once sent", `document.getElementById("attach-strip").hidden && !document.querySelector(".attach-item")`, uiWait)
	var sub struct {
		Conversation string        `json:"conversation"`
		Text         string        `json:"text"`
		Images       []bridgeImage `json:"images"`
	}
	waitFor(t, uiWait, func() bool {
		for _, op := range fb.opList() {
			if raw, ok := strings.CutPrefix(op, "submit "); ok && json.Unmarshal([]byte(raw), &sub) == nil {
				return true
			}
		}
		return false
	})
	if sub.Conversation != "c-alpha" || sub.Text != "看这张" || len(sub.Images) != 1 || sub.Images[0].Width != 6 || sub.Images[0].Height != 5 {
		t.Fatalf("submit %+v", sub)
	}
	if rel, err := filepath.Rel(n.cfg.UploadsDir(), sub.Images[0].Path); err != nil || strings.HasPrefix(rel, "..") || !strings.HasPrefix(rel, filepath.Join("cursor", "c-alpha")) {
		t.Fatalf("picture path %s", sub.Images[0].Path)
	}
	if strings.Contains(logs.String(), "shot.png") || strings.Contains(logs.String(), n.cfg.UploadsDir()) {
		t.Fatal("a picture's name or path reached the log")
	}

	// the reminder size is this device's choice on the tools page
	p.eval(`location.hash = "#/tools"; true`)
	p.until("the setting", `document.getElementById("attach-warn")?.textContent === "2 MB" && !document.getElementById("attach-setting-state")`, 3*uiWait)
	p.click("a larger size", "#attach-warn", "2 MB")
	p.until("5 MB", `document.getElementById("attach-warn").textContent === "5 MB" && localStorage.getItem("tether.ui.attach-warn") === "5"`, uiWait)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
