package node

// Page-load reports (client.metrics). The page, in the iOS shell or a
// browser, tells the node how long its last open took, once per load, in
// milliseconds on its own clock, measured from the page's start: what the
// iOS shell marked before the page ran (process start, its view, the load
// call; written into data-tether-shell on <html>), the navigation (type,
// service worker, first byte, DOM) and the page's own marks (first list
// shown, online, fresh list, a blank stack put back). A previous document
// that ended without pagehide is prev:killed plus prev_vis / prev_gap /
// prev_age (the WebContent process was killed, or the document failed to
// unload). A page that came back to the front with its connection gone
// reports the reconnect the same way (kind resume, measured from the moment
// it came back). The node keeps the last pageLoads of them in memory for
// `tether loads` (loads.list, local only) and writes one log line each.
// Numbers and fixed words only: no content, no address, nothing the client
// typed.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionLoadsList = "loads.list"
	pageLoads       = 50               // reports kept
	maxMetricsArgs  = 2048             // bytes of one report
	maxMarkMS       = 24 * 3600 * 1000 // a mark further than a day from the page's start is a clock mistake
	maxLoadCount    = 10000
)

// shellMarks is what the iOS shell knew before the page ran, as
// milliseconds relative to the page's start (negative: before it).
type shellMarks struct {
	Process    *int64 `json:"process,omitempty"`    // the app process started (prewarming may put this long before)
	View       *int64 `json:"view,omitempty"`       // the shell's view loaded: the web view was made
	Load       *int64 `json:"load,omitempty"`       // the shell asked the web view for the page
	Loads      int    `json:"loads,omitempty"`      // loads in this process so far, this one included
	Terminated int    `json:"terminated,omitempty"` // web content process terminations in this process so far
	Reason     string `json:"reason,omitempty"`     // why this load: open | retry | terminated
}

// navMarks is the page's navigation timing.
type navMarks struct {
	Type string `json:"type,omitempty"` // navigate | reload | back_forward | prerender
	SW   bool   `json:"sw"`             // the service worker served the page
	TTFB *int64 `json:"ttfb,omitempty"` // first byte of the page
	DOM  *int64 `json:"dom,omitempty"`  // DOMContentLoaded
}

// pageMarks is what the page's own script marked.
type pageMarks struct {
	Shown   *int64 `json:"shown,omitempty"`   // the first list (from cache or fresh) or conversation was painted
	Online  *int64 `json:"online,omitempty"`  // the node's hello was checked
	List    *int64 `json:"list,omitempty"`    // the fresh list was painted
	Recover *int64 `json:"recover,omitempty"` // a blank or stuck stack was put back
}

type pageFault struct {
	At      int64  `json:"at"`
	Event   string `json:"event"`
	Build   string `json:"build"`
	Page    string `json:"page"`
	PWA     bool   `json:"pwa"`
	Hidden  bool   `json:"hidden"`
	Source  string `json:"source,omitempty"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Bubbles int    `json:"bubbles"`
	Images  int    `json:"images"`
}

var diagnosticBuild = regexp.MustCompile("^[0-9a-f]{10}$")

func (fault pageFault) valid() bool {
	if fault.At < 1 || fault.At > 9999999999999 || !diagnosticBuild.MatchString(fault.Build) {
		return false
	}
	if !slices.Contains([]string{"startup-timeout", "view-blank", "frame-timeout", "shell-failed", "script", "style", "js", "rejection", "worker", "boot-failed", "interrupted"}, fault.Event) {
		return false
	}
	if !slices.Contains([]string{"list", "conversation", "approvals", "tools", "new", "notices", "notice", "confirm", "pair", "share", "error", "other"}, fault.Page) {
		return false
	}
	if !slices.Contains([]string{"", "app", "diagnostics", "ui-mode", "nav", "store", "motion", "gesture", "bubbles", "conn", "relay", "images", "sign", "keys", "markdown", "tone-components", "style", "tone", "controls"}, fault.Source) {
		return false
	}
	for _, count := range []int{fault.Line, fault.Column, fault.Bubbles, fault.Images} {
		if count < 0 || count > 1000000 {
			return false
		}
	}
	return true
}

// pageLoad is one report, as loads.list returns it.
type pageLoad struct {
	Diagnostics []pageFault `json:"diagnostics,omitempty"`
	At          int64       `json:"at"` // unix milliseconds, the node's clock
	Device      string      `json:"device"`
	Name        string      `json:"name"`
	Entry       string      `json:"entry"`              // relay | tailnet | local
	Kind        string      `json:"kind"`               // open | resume
	Hidden      *int64      `json:"hidden,omitempty"`   // resume: how long the page was hidden
	Why         string      `json:"why,omitempty"`      // blank | history | bfcache: a blank stack was put back
	Prev        string      `json:"prev,omitempty"`     // killed: the previous document had no pagehide
	PrevVis     string      `json:"prev_vis,omitempty"` // v | h: visibility at the last heartbeat
	PrevGap     *int64      `json:"prev_gap,omitempty"` // ms from that heartbeat to this open
	PrevAge     *int64      `json:"prev_age,omitempty"` // ms the previous document lived
	Shell       *shellMarks `json:"shell,omitempty"`    // open, from the iOS shell only
	Nav         *navMarks   `json:"nav,omitempty"`      // open only
	T           pageMarks   `json:"t"`
}

var (
	loadKinds   = map[string]bool{"open": true, "resume": true, "diagnostic": true}
	navTypes    = map[string]bool{"": true, "navigate": true, "reload": true, "back_forward": true, "prerender": true}
	loadReasons = map[string]bool{"": true, "open": true, "retry": true, "terminated": true}
	recoverWhys = map[string]bool{"": true, "blank": true, "history": true, "bfcache": true}
	killedPrevs = map[string]bool{"": true, "killed": true}
	prevVis     = map[string]bool{"": true, "v": true, "h": true}
)

func (n *Node) registerMetrics() {
	n.Handle(string(capability.ClientMetrics), n.clientMetrics)
	n.HandleLocal(actionLoadsList, n.loadsList)
}

// clientMetrics takes one report, checks every field against its range or
// its word list, keeps it and logs it. Whatever is wrong is a bad_request,
// never stored.
func (n *Node) clientMetrics(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if len(args) > maxMetricsArgs {
		return nil, protocol.NewError(protocol.CodeBadRequest, "report larger than %d bytes", maxMetricsArgs)
	}
	var a struct {
		Diagnostics []pageFault `json:"diagnostics,omitempty"`
		Kind        string      `json:"kind"`
		Hidden      *int64      `json:"hidden"`
		Why         string      `json:"why"`
		Prev        string      `json:"prev"`
		PrevVis     string      `json:"prev_vis"`
		PrevGap     *int64      `json:"prev_gap"`
		PrevAge     *int64      `json:"prev_age"`
		Shell       *shellMarks `json:"shell"`
		Nav         *navMarks   `json:"nav"`
		T           pageMarks   `json:"t"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	load := pageLoad{At: n.now().UnixMilli(), Device: c.Device, Entry: c.Entry, Kind: a.Kind, Hidden: a.Hidden, Why: a.Why, Prev: a.Prev, PrevVis: a.PrevVis, PrevGap: a.PrevGap, PrevAge: a.PrevAge, Shell: a.Shell, Nav: a.Nav, T: a.T}
	load.Diagnostics = a.Diagnostics
	if load.Entry == "" {
		load.Entry = "local"
	}
	if err := load.check(); err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	if d := n.rem.roster.Get(c.Device); d != nil {
		load.Name = d.Name
	}
	n.loadsMu.Lock()
	n.loads = append(n.loads, load)
	if len(n.loads) > pageLoads {
		n.loads = append(n.loads[:0], n.loads[len(n.loads)-pageLoads:]...)
	}
	n.loadsMu.Unlock()
	n.log.LogAttrs(context.Background(), slog.LevelInfo, "page load", load.attrs()...)
	return map[string]bool{"ok": true, "diagnostics": true}, nil
}

// check refuses a report with a word outside its list or a number outside
// its range.
func (l *pageLoad) check() error {
	if !loadKinds[l.Kind] {
		return fmt.Errorf("unknown load kind")
	}
	if l.Kind == "diagnostic" && (len(l.Diagnostics) == 0 || l.Nav != nil || l.Shell != nil || l.Hidden != nil || l.Prev != "" || l.Why != "" || l.T != (pageMarks{})) {
		return fmt.Errorf("diagnostic must contain only faults")
	}
	if len(l.Diagnostics) > 4 {
		return fmt.Errorf("too many diagnostic events")
	}
	for _, fault := range l.Diagnostics {
		if !fault.valid() {
			return fmt.Errorf("invalid diagnostic event")
		}
	}
	if !recoverWhys[l.Why] {
		return fmt.Errorf("why must be blank, history or bfcache")
	}
	if !killedPrevs[l.Prev] {
		return fmt.Errorf("prev must be killed")
	}
	if !prevVis[l.PrevVis] {
		return fmt.Errorf("prev_vis must be v or h")
	}
	if l.Kind == "open" && l.Hidden != nil {
		return fmt.Errorf("hidden belongs to a resume")
	}
	if l.Kind == "resume" && (l.Shell != nil || l.Nav != nil) {
		return fmt.Errorf("shell and nav belong to an open")
	}
	if l.Kind == "resume" && (l.Prev != "" || l.PrevVis != "" || l.PrevGap != nil || l.PrevAge != nil) {
		return fmt.Errorf("prev belongs to an open")
	}
	if l.Prev == "killed" {
		if l.PrevVis == "" {
			return fmt.Errorf("prev_vis must be v or h")
		}
		if l.PrevGap == nil || l.PrevAge == nil {
			return fmt.Errorf("prev_gap and prev_age belong with killed")
		}
	} else if l.PrevVis != "" || l.PrevGap != nil || l.PrevAge != nil {
		return fmt.Errorf("prev_vis, prev_gap and prev_age belong with killed")
	}
	marks := []*int64{l.Hidden, l.T.Shown, l.T.Online, l.T.List, l.T.Recover, l.PrevGap, l.PrevAge}
	if s := l.Shell; s != nil {
		if !loadReasons[s.Reason] {
			return fmt.Errorf("shell.reason must be open, retry or terminated")
		}
		if s.Loads < 0 || s.Loads > maxLoadCount || s.Terminated < 0 || s.Terminated > maxLoadCount {
			return fmt.Errorf("shell counts must be 0 to %d", maxLoadCount)
		}
		marks = append(marks, s.Process, s.View, s.Load)
	}
	if v := l.Nav; v != nil {
		if !navTypes[v.Type] {
			return fmt.Errorf("nav.type must be navigate, reload, back_forward or prerender")
		}
		marks = append(marks, v.TTFB, v.DOM)
	}
	for _, m := range marks {
		if m != nil && (*m < -maxMarkMS || *m > maxMarkMS) {
			return fmt.Errorf("marks must be within a day of the page's start")
		}
	}
	return nil
}

// attrs is the report as one log line: the device, the kind, and each
// mark that is there.
func (l *pageLoad) attrs() []slog.Attr {
	out := []slog.Attr{slog.String("device", logDevice(l.Device)), slog.String("entry", l.Entry), slog.String("kind", l.Kind)}
	if len(l.Diagnostics) > 0 {
		out = append(out, slog.Any("diagnostics", l.Diagnostics))
	}
	ms := func(key string, v *int64) {
		if v != nil {
			out = append(out, slog.Int64(key, *v))
		}
	}
	ms("hidden_ms", l.Hidden)
	if s := l.Shell; s != nil {
		if before := s.before(); before != nil {
			out = append(out, slog.Int64("shell_ms", *before))
		}
		ms("launch_ms", s.launch())
		ms("webkit_ms", s.webkit())
		out = append(out, slog.Int("loads", s.Loads), slog.Int("terminated", s.Terminated))
		if s.Reason != "" {
			out = append(out, slog.String("reason", s.Reason))
		}
	}
	if v := l.Nav; v != nil {
		if v.Type != "" {
			out = append(out, slog.String("nav", v.Type))
		}
		out = append(out, slog.Bool("sw", v.SW))
		ms("ttfb_ms", v.TTFB)
		ms("dom_ms", v.DOM)
	}
	ms("shown_ms", l.T.Shown)
	ms("online_ms", l.T.Online)
	ms("list_ms", l.T.List)
	ms("recover_ms", l.T.Recover)
	if l.Why != "" {
		out = append(out, slog.String("why", l.Why))
	}
	if l.Prev != "" {
		out = append(out, slog.String("prev", l.Prev))
	}
	if l.PrevVis != "" {
		out = append(out, slog.String("prev_vis", l.PrevVis))
	}
	ms("prev_gap_ms", l.PrevGap)
	ms("prev_age_ms", l.PrevAge)
	return out
}

// before is how long the shell had been up before the page started: from
// the process start, or from its view when the process start is unknown.
func (s *shellMarks) before() *int64 {
	switch {
	case s.Process != nil:
		v := -*s.Process
		return &v
	case s.View != nil:
		v := -*s.View
		return &v
	}
	return nil
}

// launch is the app's own start: process start to its view.
func (s *shellMarks) launch() *int64 {
	if s.Process == nil || s.View == nil {
		return nil
	}
	v := *s.View - *s.Process
	return &v
}

// webkit is from the load call to the page's start: the web content
// process coming up and the navigation beginning.
func (s *shellMarks) webkit() *int64 {
	if s.Load == nil {
		return nil
	}
	v := -*s.Load
	return &v
}

// loadsList returns the kept reports, newest first, at most limit (default
// and at most pageLoads).
func (n *Node) loadsList(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Limit int `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Limit <= 0 || a.Limit > pageLoads {
		a.Limit = pageLoads
	}
	n.loadsMu.Lock()
	defer n.loadsMu.Unlock()
	out := make([]pageLoad, 0, min(a.Limit, len(n.loads)))
	for i := len(n.loads) - 1; i >= 0 && len(out) < a.Limit; i-- {
		out = append(out, n.loads[i])
	}
	return out, nil
}
