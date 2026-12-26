package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// cmdUpdate is the node's self-update from the command line: what it runs
// and what its release source offers (status), ask the source now (check),
// install what it offers (apply), and whether it installs by itself (auto).
// The node verifies the release against the publisher key compiled into
// it; nothing here names an address.
func cmdUpdate(args []string, stdout, stderr io.Writer) int {
	verb, on := "status", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
		if verb == "auto" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			on, args = args[0], args[1:]
		}
	}
	c := newCLIFlags("update", stderr)
	wait := c.fs.Duration("wait", 0, "with apply: how long the node prefers hosts idle before it restarts on tether-idle only (default 30m)")
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if verb != "apply" && *wait != 0 {
			return "", nil, errors.New("--wait goes with apply")
		}
		switch verb {
		case "status":
			return "node.update.check", map[string]any{}, nil
		case "check":
			return "node.update.check", map[string]any{"refresh": true}, nil
		case "apply":
			a := map[string]any{}
			if *wait < 0 {
				return "", nil, errors.New("--wait must not be negative")
			}
			if *wait > 0 {
				a["wait"] = wait.String()
			}
			return "node.update.apply", a, nil
		case "auto":
			if on != "on" && on != "off" {
				return "", nil, errors.New("usage: tether update auto on|off")
			}
			return "node.update.auto", map[string]any{"on": on == "on"}, nil
		}
		return "", nil, fmt.Errorf("unknown verb %q (status, check, apply, auto on|off)", verb)
	}
	return cliRun("update", c, args, stdout, stderr, build, printUpdate)
}

// printUpdate is the node's update view in a few lines.
func printUpdate(w io.Writer, res json.RawMessage) {
	var v struct {
		Current      string `json:"current"`
		Serial       int64  `json:"serial"`
		Latest       string `json:"latest"`
		LatestSerial int64  `json:"latest_serial"`
		Available    bool   `json:"available"`
		Auto         bool   `json:"auto"`
		State        string `json:"state"`
		CheckedAt    string `json:"checked_at"`
		Error        string `json:"error"`
	}
	_ = json.Unmarshal(res, &v)
	fmt.Fprintf(w, "running    %s (serial %d)\n", dash(v.Current), v.Serial)
	switch {
	case v.Latest == "" && v.LatestSerial == 0:
		fmt.Fprintln(w, "latest     not known yet")
	case v.Available:
		fmt.Fprintf(w, "latest     %s (serial %d), not installed\n", dash(v.Latest), v.LatestSerial)
	default:
		fmt.Fprintf(w, "latest     %s (serial %d)\n", dash(v.Latest), v.LatestSerial)
	}
	fmt.Fprintf(w, "state      %s\n", updateStateText(v.State))
	if v.Error != "" {
		fmt.Fprintf(w, "error      %s\n", v.Error)
	}
	auto := "off"
	if v.Auto {
		auto = "on"
	}
	fmt.Fprintf(w, "auto       %s\n", auto)
	if t, err := time.Parse(time.RFC3339, v.CheckedAt); err == nil {
		fmt.Fprintf(w, "checked    %s\n", t.Local().Format("2006-01-02 15:04:05"))
	}
}

func updateStateText(state string) string {
	switch state {
	case "staged":
		return "staged (in place; restarts when tether has no in-flight delivery)"
	case "waiting-idle":
		return "waiting-idle (waiting for hosts to go idle)"
	default:
		return dash(state)
	}
}
