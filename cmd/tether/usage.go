package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	usagepkg "github.com/Miks221/tether-public/internal/usage"
)

const usageHelp = `usage:
  tether usage [cursor|kiro|antigravity|codex|dsh] [--refresh] [--json]
`

// cmdUsage prints how much of each host is left. One app prints one report;
// none prints all five. A report's error word is still a successful command.
func cmdUsage(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("usage", stderr)
	refresh := c.fs.Bool("refresh", false, "ask upstream again, within the node's 30s limit")
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	app := ""
	rest := c.fs.Args()
	if len(rest) > 0 {
		app = rest[0]
		if err := c.fs.Parse(rest[1:]); err != nil {
			return 2
		}
		rest = c.fs.Args()
	}
	if c.refuseRemote("usage", stderr) {
		return 2
	}
	if len(rest) > 0 {
		fmt.Fprintf(stderr, "tether usage: unexpected argument %q\n%s", rest[0], usageHelp)
		return 2
	}
	apps := usagepkg.Apps
	if app != "" {
		if !usagepkg.ValidApp(app) {
			fmt.Fprintf(stderr, "tether usage: app is cursor, kiro, antigravity, codex or dsh\n")
			return 2
		}
		apps = []string{app}
	}
	relayHost, nodeID, err := c.relayTarget()
	if err != nil {
		fmt.Fprintf(stderr, "tether usage: %v\n", err)
		return 2
	}
	base, err := c.nodeURL()
	if err != nil {
		fmt.Fprintf(stderr, "tether usage: %v\n", err)
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether usage: %v\n", err)
		return 1
	}
	var reports []json.RawMessage
	for _, name := range apps {
		body := map[string]any{"app": name}
		if *refresh {
			body["refresh"] = true
		}
		res, err := callWithBridgeWait("usage.get", func() (json.RawMessage, error) {
			switch {
			case base != nil:
				return callRemote(cfg, base, "usage.get", body)
			case c.target().viaRelay():
				return callRelay(cfg, relayHost, nodeID, "usage.get", body)
			default:
				return callNode(cfg, "usage.get", body)
			}
		})
		if err != nil {
			fmt.Fprintf(stderr, "tether usage: %v\n", err)
			return 1
		}
		reports = append(reports, res)
	}
	if *c.asJSON {
		var raw []byte
		if len(reports) == 1 {
			raw = reports[0]
		} else {
			raw, _ = json.Marshal(reports)
		}
		var pretty bytesBuffer
		if err := pretty.indent(raw); err != nil {
			fmt.Fprintln(stdout, string(raw))
		} else {
			fmt.Fprintln(stdout, pretty.String())
		}
		return 0
	}
	for _, raw := range reports {
		writeUsageText(stdout, raw)
	}
	return 0
}

// bytesBuffer is a tiny indent helper so this file does not need bytes for one call.
type bytesBuffer struct{ b strings.Builder }

func (p *bytesBuffer) indent(raw []byte) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	p.b.Write(out)
	return nil
}

func (p *bytesBuffer) String() string { return p.b.String() }

func writeUsageText(w io.Writer, raw json.RawMessage) {
	var rep usagepkg.Report
	if json.Unmarshal(raw, &rep) != nil {
		fmt.Fprintln(w, string(raw))
		return
	}
	age := "just now"
	if !rep.FetchedAt.IsZero() {
		d := time.Since(rep.FetchedAt)
		if d < 0 {
			d = 0
		}
		age = d.Truncate(time.Second).String() + " ago"
	}
	fmt.Fprintf(w, "%s  plan %s  account %s  source %s  %s\n", rep.App, dash(rep.Plan), dash(rep.Account), dash(rep.Source), age)
	for _, m := range rep.Meters {
		fmt.Fprintf(w, "  %s", m.Label)
		if m.Percent != nil {
			fmt.Fprintf(w, "  %.2f%%", *m.Percent)
		}
		if m.Used != nil || m.Limit != nil {
			fmt.Fprint(w, "  ")
			if m.Used != nil {
				fmt.Fprintf(w, "%g", *m.Used)
			} else {
				fmt.Fprint(w, "-")
			}
			fmt.Fprint(w, "/")
			if m.Limit != nil {
				fmt.Fprintf(w, "%g", *m.Limit)
			} else {
				fmt.Fprint(w, "-")
			}
			if m.Unit != "" {
				fmt.Fprintf(w, " %s", m.Unit)
			}
		}
		if m.ResetsAt != nil {
			fmt.Fprintf(w, "  resets %s", m.ResetsAt.Format(time.RFC3339))
		}
		fmt.Fprintln(w)
	}
	for _, b := range rep.Balances {
		fmt.Fprintf(w, "  %s  %g %s\n", b.Label, b.Amount, b.Currency)
	}
	if rep.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", rep.Error)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
