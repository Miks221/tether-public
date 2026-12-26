package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Miks221/tether-public/internal/cursorhold"
)

const cursorHoldLocal = "the hold is about the Cursor of this computer"

// holdWait outlasts the node's wait for the history reader to close.
const holdWait = 40 * time.Second

// cursorHold runs `tether cursor hold` and `tether cursor release`. With the
// node down it writes (or removes) the hold file itself: the node honours it
// when it starts, and a node that is not running reads nothing meanwhile.
func cursorHold(verb string, args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("cursor "+verb, cursorHoldLocal, stderr)
	var forFlag, reason *string
	if verb == "hold" {
		forFlag = c.fs.String("for", cursorhold.DefaultFor.String(), "how long the hold lasts, 1m to 6h; it then ends by itself")
		reason = c.fs.String("reason", cursorhold.DefaultReason, "a short lowercase word for the log (a-z, 0-9, . _ -)")
	}
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	if c.refuseRemote("cursor "+verb, stderr) {
		return 2
	}
	if c.fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tether cursor %s: unexpected argument %q\n", verb, c.fs.Arg(0))
		return 2
	}
	var hold cursorhold.Hold
	actionArgs := map[string]any{}
	if verb == "hold" {
		d, err := time.ParseDuration(*forFlag)
		if err == nil {
			hold, err = cursorhold.New(time.Now(), d, *reason)
		}
		if err != nil {
			fmt.Fprintf(stderr, "tether cursor hold: %v\n", err)
			return 2
		}
		actionArgs = map[string]any{"for": *forFlag, "reason": hold.Reason}
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor %s: %v\n", verb, err)
		return 1
	}
	res, err := callNodeWithin(cfg, "cursor."+verb, actionArgs, holdWait)
	if errors.Is(err, errNodeDown) {
		path := cfg.CursorHoldPath()
		out := map[string]any{"node_running": false}
		if verb == "hold" {
			err = cursorhold.Write(path, hold)
			out["held"], out["since"], out["until"], out["reason"] = true, hold.Since, hold.Until, hold.Reason
		} else {
			var had bool
			if h, ok, rerr := cursorhold.Read(path); rerr == nil && ok && h.Active(time.Now()) {
				had = true
			}
			err = cursorhold.Remove(path)
			out["released"] = had
		}
		if err != nil {
			fmt.Fprintf(stderr, "tether cursor %s: node not running, and the hold file: %v\n", verb, err)
			return 1
		}
		res, _ = json.Marshal(out)
	} else if err != nil {
		fmt.Fprintf(stderr, "tether cursor %s: %v\n", verb, err)
		return 1
	}
	printAnswer(stdout, res, *c.asJSON, printHold)
	return 0
}

func printHold(w io.Writer, res json.RawMessage) {
	var st struct {
		Held        bool       `json:"held"`
		Until       *time.Time `json:"until"`
		Reason      string     `json:"reason"`
		Released    *bool      `json:"released"`
		NodeRunning *bool      `json:"node_running"`
	}
	_ = json.Unmarshal(res, &st)
	down := st.NodeRunning != nil && !*st.NodeRunning
	switch {
	case st.Released != nil && *st.Released:
		fmt.Fprint(w, "released")
	case st.Released != nil:
		fmt.Fprint(w, "no hold to release")
	case st.Held && st.Until != nil:
		fmt.Fprintf(w, "Cursor held (%s) until %s", st.Reason, st.Until.Local().Format("15:04:05"))
		if !down {
			fmt.Fprint(w, "; the node holds no handle on state.vscdb")
		}
	default:
		fmt.Fprint(w, "not held")
	}
	if down {
		fmt.Fprint(w, " (node not running; it reads the hold file when it starts)")
	}
	fmt.Fprintln(w)
}
