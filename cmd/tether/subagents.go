package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const subagentsUsage = `usage:
  tether cursor subagents on|off|status [--config F] [--json] [--node URL | --relay https://HOST --node-id ID]
on: a Cursor turn offers its subagents every variant of the models switched on in
Cursor's settings that needs no Max Mode (fast variants cost more); off leaves Cursor as it is.
`

// cmdCursorSubagents turns the subagent variants switch on or off
// (cursor.subagents.set), or shows it (cursor.status). --json prints
// {on, windows, windows_applied} for all three verbs.
func cmdCursorSubagents(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("cursor subagents", stderr)
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	verb := ""
	if rest := c.fs.Args(); len(rest) > 0 {
		verb = rest[0]
		if err := c.fs.Parse(rest[1:]); err != nil {
			return 2
		}
	}
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		switch verb {
		case "status":
			return "cursor.status", nil, nil
		case "on", "off":
			return "cursor.subagents.set", map[string]any{"on": verb == "on"}, nil
		}
		return "", nil, errors.New("want on, off or status\n" + subagentsUsage)
	}
	asJSON := *c.asJSON
	*c.asJSON = false
	return cliExec("cursor subagents", c, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var st struct {
			On      bool `json:"on"`
			Windows int  `json:"windows"`
			Applied int  `json:"windows_applied"`
		}
		if verb == "status" {
			var full struct {
				Sub *json.RawMessage `json:"subagent_variants"`
			}
			if json.Unmarshal(res, &full) != nil || full.Sub == nil {
				fmt.Fprintln(w, "this node does not know the subagent variants switch")
				return
			}
			res = *full.Sub
		}
		_ = json.Unmarshal(res, &st)
		if asJSON {
			_ = json.NewEncoder(w).Encode(st)
			return
		}
		state := "off"
		if st.On {
			state = "on"
		}
		fmt.Fprintf(w, "Cursor subagent variants %s; %d of %d agent windows apply it\n", state, st.Applied, st.Windows)
	})
}
