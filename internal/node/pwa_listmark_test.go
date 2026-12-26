//go:build uicheck

package node

import (
	"testing"
	"time"
)

// TestPWAListHostIndicators checks the list mark: status dots sit on the
// title line, each host draws its own running indicator (Cursor's for a
// host that has none), and a Molten row uses Molten's dot colours.
func TestPWAListHostIndicators(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	ws := "/synthetic/marks"
	row := func(id, title string, extra map[string]any) map[string]any {
		out := map[string]any{"id": id, "title": title, "workspace": ws, "updated_at": now, "status": "completed", "generating": false}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	cursor := []map[string]any{
		row("mark-glass-unread", "Synthetic glass unread", map[string]any{"unread": true}),
		row("mark-glass-ask", "Synthetic glass ask", map[string]any{"asking": true}),
		row("mark-run-one", "Synthetic running one line", map[string]any{"status": "generating", "generating": true}),
		row("mark-run-two", "Synthetic running two lines with a long title for the narrow row", map[string]any{"status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)}),
		row("mark-molten-unread", "Synthetic molten unread", map[string]any{"source": "molten", "unread": true}),
		row("mark-molten-ask", "Synthetic molten ask", map[string]any{"source": "molten", "asking": true}),
		row("mark-molten-run", "Synthetic molten running", map[string]any{"source": "molten", "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)}),
	}
	p.lookList("conversations.list", func() []map[string]any { return cursor })
	p.pickHost("codex")
	p.pickHost("cursor")
	p.until("the Cursor list", `document.querySelectorAll("#conv-list a.conv").length === 7`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)

	align := `(() => {
	  const mid = (r) => (r.top + r.bottom) / 2;
	  return [...document.querySelectorAll("#conv-list a.conv")].map((a) => {
	    const title = a.querySelector(".title");
	    const text = [...title.childNodes].find((n) => n.nodeType === 3 && n.textContent.trim());
	    const range = document.createRange();
	    range.selectNodeContents(text);
	    const face = title.querySelector(".list-dot[data-kind] .list-dot-face") || title.querySelector(".work-mark");
	    const lines = a.querySelector(".meta") ? 2 : 1;
	    return { id: (a.getAttribute("href") || "").split("/").pop(), lines, delta: Math.abs(mid(range.getBoundingClientRect()) - mid(face.getBoundingClientRect())) };
	  });
	})()`
	type lineAlign struct {
		ID    string  `json:"id"`
		Lines int     `json:"lines"`
		Delta float64 `json:"delta"`
	}
	checkAlign := func(width int) {
		t.Helper()
		p.viewport(width, 700)
		for _, issue := range p.layout(width) {
			t.Errorf("list at %d px: %s", width, issue)
		}
		var got []lineAlign
		p.evalInto(align, &got)
		if len(got) != 7 {
			t.Fatalf("align at %d: %d rows", width, len(got))
		}
		one, two := false, false
		for _, row := range got {
			if row.Delta > 1 {
				t.Errorf("at %d px %s (%d lines) is %.2f px off the title line", width, row.ID, row.Lines, row.Delta)
			}
			if row.Lines == 1 {
				one = true
			}
			if row.Lines == 2 {
				two = true
			}
		}
		if !one || !two {
			t.Errorf("at %d px want both a one-line and a two-line row, got %+v", width, got)
		}
	}
	checkAlign(390)
	checkAlign(320)

	link := func(id string) string { return `document.querySelector('#conv-list a[href$="` + id + `"]')` }
	var glass, moltenUnread, moltenAsk lookDot
	p.evalInto(lookDotJS(link("mark-glass-unread")), &glass)
	p.evalInto(lookDotJS(link("mark-molten-unread")), &moltenUnread)
	p.evalInto(lookDotJS(link("mark-molten-ask")), &moltenAsk)
	if glass.Kind != "unread" || !colorsClose(glass.Face, rgba(39, 120, 193, 1)) {
		t.Errorf("glass unread: %+v; want #2778C1", glass)
	}
	if moltenUnread.Kind != "unread" || !colorsClose(moltenUnread.Face, rgba(11, 109, 211, 1)) {
		t.Errorf("molten unread light: %+v; want #0B6DD3", moltenUnread)
	}
	if moltenAsk.Kind != "ask" || !colorsClose(moltenAsk.Face, rgba(170, 99, 0, 1)) {
		t.Errorf("molten ask light: %+v; want #AA6300", moltenAsk)
	}
	var glassAsk lookDot
	p.evalInto(lookDotJS(link("mark-glass-ask")), &glassAsk)
	if !colorsClose(glassAsk.Face, rgba(241, 180, 103, 1)) {
		t.Errorf("glass ask: %+v; want #F1B467", glassAsk)
	}
	p.scheme("dark")
	p.evalInto(lookDotJS(link("mark-molten-unread")), &moltenUnread)
	p.evalInto(lookDotJS(link("mark-molten-ask")), &moltenAsk)
	if !colorsClose(moltenUnread.Face, rgba(113, 174, 255, 1)) || !colorsClose(moltenAsk.Face, rgba(246, 159, 22, 1)) {
		t.Errorf("molten dark unread %+v ask %+v; want #71AEFF and #F69F16", moltenUnread, moltenAsk)
	}
	p.scheme("light")

	p.until("cursor running mark", `((a) => { const m = a.querySelector(".title > .work-mark"); return m?.dataset.host === "cursor" && m.dataset.indicator === "cursor" && m.querySelectorAll(".work-dots > circle").length === 9; })(`+link("mark-run-one")+`)`, uiWait)
	p.until("molten running row", `((a) => { const m = a && a.querySelector(".title > .work-mark"); return !!m && a.dataset.host === "cursor-molten" && m.dataset.host === "cursor-molten" && m.dataset.indicator === "cursor" && m.querySelectorAll(".work-dots > circle").length === 9; })(`+link("mark-molten-run")+`)`, uiWait)
	// The grid has no disk. Its grey is the same tertiary the other marks use, in both themes.
	grid := `(() => {
	  const marks = [...document.querySelectorAll("#conv-list .work-mark[data-indicator=cursor]")];
	  const sample = getComputedStyle(document.querySelector("#conv-list .when")).color;
	  return marks.map((m) => {
	    const s = getComputedStyle(m);
	    const dot = getComputedStyle(m.querySelector(".work-dots")).color;
	    return { bg: s.backgroundColor, radius: s.borderRadius, slot: Math.round(m.getBoundingClientRect().width), same: dot === sample };
	  });
	})()`
	type gridMark struct {
		Bg, Radius string
		Slot       int
		Same       bool
	}
	checkGrid := func(scheme string) {
		t.Helper()
		var got []gridMark
		p.evalInto(grid, &got)
		if len(got) < 2 {
			t.Fatalf("%s: %d cursor grids", scheme, len(got))
		}
		for _, m := range got {
			if (m.Bg != "rgba(0, 0, 0, 0)" && m.Bg != "transparent") || m.Radius == "50%" || m.Slot != 14 || !m.Same {
				t.Errorf("%s grid %+v; want no disk, a 14px slot, tertiary grey", scheme, m)
			}
		}
	}
	checkGrid("light")
	p.scheme("dark")
	checkGrid("dark")
	p.scheme("light")

	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.until("reduced motion holds the cursor grid", `(() => { const c = document.querySelector("#conv-list .work-mark[data-indicator=cursor] .work-dots > circle"); return !!c && c.getClientRects().length > 0 && getComputedStyle(c).animationName === "none"; })()`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)
	p.until("the grid runs again", `getComputedStyle(document.querySelector("#conv-list .work-mark[data-indicator=cursor] .work-dots > circle")).animationName !== "none"`, uiWait)

	hosts := []struct {
		host, indicator string
		dots, arc       bool
	}{
		{"codex", "codex", false, false},
		{"kiro", "kiro", false, false},
		{"dsh", "dsh", false, true},
		{"antigravity", "cursor", true, false},
	}
	for _, h := range hosts {
		id := "mark-" + h.host
		p.lookList(h.host+".conversations.list", func() []map[string]any {
			return []map[string]any{row(id, "Synthetic "+h.host+" running", map[string]any{"status": "generating", "generating": true})}
		})
		p.pickHost(h.host)
		p.until(h.host+" running mark", `((a) => { const m = a && a.querySelector(".title > .work-mark"); if (!m) return false; const dots = m.querySelectorAll(".work-dots > circle").length === 9; const arc = !!m.querySelector(".dsh-arc"); const dot = m.querySelector(".work-dots > circle"); const moving = getComputedStyle(m).animationName !== "none" || (!!dot && getComputedStyle(dot).animationName !== "none"); return a.dataset.host === `+jsonString(h.host)+` && m.dataset.host === `+jsonString(h.host)+` && m.dataset.indicator === `+jsonString(h.indicator)+` && dots === `+fmtBool(h.dots)+` && arc === `+fmtBool(h.arc)+` && moving; })(`+link(id)+`)`, uiWait)
		p.viewport(320, 700)
		var delta float64
		p.evalInto(`(() => { const a = `+link(id)+`; const title = a.querySelector(".title"); const text = [...title.childNodes].find((n) => n.nodeType === 3); const range = document.createRange(); range.selectNodeContents(text); const face = title.querySelector(".work-mark"); const mid = (r) => (r.top + r.bottom) / 2; return Math.abs(mid(range.getBoundingClientRect()) - mid(face.getBoundingClientRect())); })()`, &delta)
		if delta > 1 {
			t.Errorf("%s mark at 320 px is %.2f px off the title line", h.host, delta)
		}
	}

	p.pickHost("dsh")
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.until("reduced motion holds DSH's arc", `(() => { const m = document.querySelector("#conv-list .work-mark[data-indicator=dsh]"); const arc = m && m.querySelector(".dsh-arc"); return !!m && m.getClientRects().length > 0 && getComputedStyle(m).animationName === "none" && !!arc && getComputedStyle(arc).animationName === "none"; })()`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)

	var unknown struct {
		Host, Indicator string
		Dots            int
	}
	p.evalInto(`(async () => { const { workMark } = await import("/app/activity.js"); const m = workMark("mystery-host"); return { host: m.dataset.host, indicator: m.dataset.indicator, dots: m.querySelectorAll(".work-dots > circle").length }; })()`, &unknown)
	if unknown.Host != "mystery-host" || unknown.Indicator != "cursor" || unknown.Dots != 9 {
		t.Errorf("unknown host mark: %+v; want host mystery-host, Cursor's grid", unknown)
	}
	p.viewport(390, 844)
	p.clean("list host marks")
}

func fmtBool(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
