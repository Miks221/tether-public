package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// cmdLoads prints the page-load reports the node received (loads.list):
// how long each open of the page took, newest first. A local-only verb:
// the reports stay on the node's computer.
func cmdLoads(args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("loads", "the node keeps its page-load reports on its own computer only", stderr)
	limit := c.fs.Int("limit", 20, "number of reports, newest first")
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if *limit < 1 {
			return "", nil, errors.New("--limit must be 1 or more")
		}
		return "loads.list", map[string]any{"limit": *limit}, nil
	}
	return cliRun("loads", c, args, stdout, stderr, build, printLoads)
}

// pageLoadRow is one loads.list entry as the CLI reads it (internal/node
// metrics.go writes it).
type pageLoadRow struct {
	Diagnostics []struct {
		At     int64  `json:"at"`
		Event  string `json:"event"`
		Page   string `json:"page"`
		Source string `json:"source"`
		Line   int    `json:"line"`
	} `json:"diagnostics"`
	At      int64  `json:"at"`
	Device  string `json:"device"`
	Name    string `json:"name"`
	Entry   string `json:"entry"`
	Kind    string `json:"kind"`
	Hidden  *int64 `json:"hidden"`
	Why     string `json:"why"`
	Prev    string `json:"prev"`
	PrevVis string `json:"prev_vis"`
	PrevGap *int64 `json:"prev_gap"`
	PrevAge *int64 `json:"prev_age"`
	Shell   *struct {
		Process    *int64 `json:"process"`
		View       *int64 `json:"view"`
		Load       *int64 `json:"load"`
		Loads      int    `json:"loads"`
		Terminated int    `json:"terminated"`
		Reason     string `json:"reason"`
	} `json:"shell"`
	Nav *struct {
		Type string `json:"type"`
		SW   bool   `json:"sw"`
		TTFB *int64 `json:"ttfb"`
		DOM  *int64 `json:"dom"`
	} `json:"nav"`
	T struct {
		Shown   *int64 `json:"shown"`
		Online  *int64 `json:"online"`
		List    *int64 `json:"list"`
		Recover *int64 `json:"recover"`
	} `json:"t"`
}

// printLoads is one line per report: when, which device, open or resume,
// then the timeline in seconds. SHELL is how long the iOS shell had been up
// before the page started (its white screen; "-" from a browser); SHOWN,
// ONLINE and LIST count from the page's start (from the moment it came
// back to the front for a resume). NOTES has the rest: the app's own
// launch, the web content process coming up, a reload or a retry, the
// service worker, how long a resumed page had been hidden.
func printLoads(w io.Writer, res json.RawMessage) {
	var list []pageLoadRow
	_ = json.Unmarshal(res, &list)
	if len(list) == 0 {
		fmt.Fprintln(w, "no page loads reported yet")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WHEN\tDEVICE\tKIND\tVIA\tSHELL\tTTFB\tSHOWN\tONLINE\tLIST\tNOTES")
	for _, l := range list {
		name := l.Name
		if name == "" {
			name = l.Device
		}
		var shell, ttfb *int64
		if s := l.Shell; s != nil {
			switch {
			case s.Process != nil:
				v := -*s.Process
				shell = &v
			case s.View != nil:
				v := -*s.View
				shell = &v
			}
		}
		if l.Nav != nil {
			ttfb = l.Nav.TTFB
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			time.UnixMilli(l.At).Local().Format("01-02 15:04:05"), name, l.Kind, l.Entry,
			seconds(shell), seconds(ttfb), seconds(l.T.Shown), seconds(l.T.Online), seconds(l.T.List), strings.Join(loadNotes(l), ", "))
	}
	tw.Flush()
}

// loadNotes is what the columns do not show.
func loadNotes(l pageLoadRow) []string {
	var notes []string
	for _, fault := range l.Diagnostics {
		detail := time.UnixMilli(fault.At).Local().Format("01-02 15:04:05") + " " + fault.Event + " " + fault.Page
		if fault.Source != "" {
			detail += fmt.Sprintf(" %s:%d", fault.Source, fault.Line)
		}
		notes = append(notes, detail)
	}
	if l.Hidden != nil {
		notes = append(notes, "hidden "+(time.Duration(*l.Hidden)*time.Millisecond).Truncate(time.Second).String())
	}
	if s := l.Shell; s != nil {
		if s.Process != nil && s.View != nil {
			v := *s.View - *s.Process
			notes = append(notes, "launch "+seconds(&v))
		}
		if s.Load != nil {
			v := -*s.Load
			notes = append(notes, "webkit "+seconds(&v))
		}
		if s.Reason != "" && s.Reason != "open" {
			notes = append(notes, s.Reason)
		}
		if s.Loads > 1 {
			notes = append(notes, fmt.Sprintf("load #%d", s.Loads))
		}
		if s.Terminated > 0 {
			notes = append(notes, fmt.Sprintf("terminated x%d", s.Terminated))
		}
	}
	if l.Why != "" {
		notes = append(notes, l.Why)
	}
	if l.T.Recover != nil {
		notes = append(notes, "recover "+seconds(l.T.Recover))
	}
	if l.Prev == "killed" {
		notes = append(notes, "killed")
	}
	if l.PrevVis == "h" {
		notes = append(notes, "was hidden")
	} else if l.PrevVis == "v" {
		notes = append(notes, "was visible")
	}
	if l.PrevGap != nil {
		notes = append(notes, "gap "+seconds(l.PrevGap))
	}
	if l.PrevAge != nil {
		notes = append(notes, "lived "+seconds(l.PrevAge))
	}
	if v := l.Nav; v != nil {
		if v.Type != "" && v.Type != "navigate" {
			notes = append(notes, v.Type)
		}
		if v.SW {
			notes = append(notes, "sw")
		} else {
			notes = append(notes, "no sw")
		}
		if v.DOM != nil {
			notes = append(notes, "dom "+seconds(v.DOM))
		}
	}
	return notes
}

// seconds prints milliseconds as seconds with one decimal; "-" for none.
func seconds(ms *int64) string {
	if ms == nil {
		return "-"
	}
	return fmt.Sprintf("%.1fs", float64(*ms)/1000)
}
