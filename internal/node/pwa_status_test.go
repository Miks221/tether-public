//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// TestPWAStatusNotRead: a cursor.status that fails while the connection is
// up leaves the status bar connected, with a note that the status was not
// read; the 工具 page says why and its 刷新 reports the failure instead of
// success; a read that works takes the note away, and a later failure keeps
// the last status on show, marked as the last one read. Every text is made up.
func TestPWAStatusNotRead(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	var failing atomic.Bool
	failing.Store(true)
	n.Handle(string(capability.CursorStatus), func(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
		if failing.Load() {
			return nil, protocol.NewError(protocol.CodeInternal, "synthetic status failure")
		}
		return n.cursorStatus(ctx, c, args)
	})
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
	p.until("list", `location.hash === "#/"`, uiWait)

	const bar = `document.getElementById("status")`
	const summary = `(document.querySelector(".cursor-summary")?.textContent || "")`
	const toastText = `(document.getElementById("toast").textContent || "")`
	p.until("bar: connected, status not read", `((s) => s.dataset.state === "online" && s.textContent === "已连接 · Cursor 状态没读到" && s.title.includes("synthetic status failure"))(`+bar+`)`, uiWait)

	p.eval(`(location.hash = "#/tools/runtime", true)`)
	p.until("tools: why", summary+` === "没读到 Cursor 状态：电脑返回了一个还不认识的错误 synthetic status failure"`, uiWait)
	p.click("refresh that fails", "section .head button", "刷新")
	p.until("refresh reports the failure", toastText+`.includes("没读到 Cursor 状态：电脑返回了一个还不认识的错误") && `+toastText+`.includes("synthetic status failure")`, uiWait)

	failing.Store(false)
	p.click("refresh that works", "section .head button", "刷新")
	p.until("tools: the status", `!document.querySelector(".cursor-summary .warn") && `+summary+`.includes("运行中")`, uiWait)
	p.until("bar: connected", `((s) => s.dataset.state === "online" && s.textContent === "已连接" && s.title.includes("Cursor 运行中"))(`+bar+`)`, uiWait)

	failing.Store(true)
	p.click("refresh that fails again", "section .head button", "刷新")
	p.until("tools: the last status, marked", summary+`.startsWith("这次没读到 Cursor 状态（电脑返回了一个还不认识的错误），下面是上次读到的。") && `+summary+`.includes("synthetic status failure") && `+summary+`.includes("运行中")`, uiWait)
	p.until("bar: status not read again", bar+`.textContent === "已连接 · Cursor 状态没读到"`, uiWait)
	p.clean("status not read")
}

// TestPWAStatusKeepsTheNewestAnswer: a cursor.status that fails after a later
// one has answered does not take that answer back.
func TestPWAStatusKeepsTheNewestAnswer(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	held, release, failed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	n.Handle(string(capability.CursorStatus), func(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
		if calls.Add(1) > 1 {
			return n.cursorStatus(ctx, c, args)
		}
		close(held)
		defer close(failed)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, protocol.NewError(protocol.CodeInternal, "synthetic late failure")
	})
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
	p.until("list", `location.hash === "#/"`, uiWait)
	waitClosed(t, held, "the first cursor.status")

	const connected = `((s) => s.dataset.state === "online" && s.textContent === "已连接" && s.title.includes("Cursor 运行中"))(document.getElementById("status"))`
	p.eval(`(location.hash = "#/tools/runtime", true)`)
	p.click("refresh", "section .head button", "刷新")
	p.until("a later status", connected, uiWait)
	close(release)
	waitClosed(t, failed, "the first cursor.status failing")
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var ok bool
		p.evalInto(connected, &ok)
		if !ok {
			t.Fatalf("the earlier call's failure replaced the later answer; %s", p.state())
		}
	}
	p.clean("newest answer")
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(uiWait):
		t.Fatalf("%s: not within %v", what, uiWait)
	}
}
