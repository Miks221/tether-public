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

const passkeyUsage = `usage:
  tether passkey list [--lines]   passkeys that may approve new devices over the relay
                                  (--lines: one line each for tether passkey add on another node)
  tether passkey add LINE|-       trust a passkey another node lists (- reads the line from stdin;
                                  use - when the line starts with "-")
  tether passkey revoke ID        stop trusting a passkey (devices it approved stay; tether devices revoke)
`

// cmdPasskey manages the passkeys of this node. Local only: a passkey can
// pair devices, so only the node's own computer changes the list (a device
// granted passkey.register can add one from the page).
func cmdPasskey(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, passkeyUsage)
		return 2
	}
	const why = "the node keeps its passkeys on its own computer only"
	verb, rest := args[0], args[1:]
	switch verb {
	case "list":
		c := newLocalCLIFlags("passkey list", why, stderr)
		lines := c.fs.Bool("lines", false, "print each passkey as a line for tether passkey add")
		return cliRun("passkey list", c, rest, stdout, stderr, noArgs("passkey.list", nil), func(w io.Writer, res json.RawMessage) {
			var list []struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Added int64  `json:"added"`
				By    string `json:"by"`
				Line  string `json:"line"`
			}
			_ = json.Unmarshal(res, &list)
			if *lines {
				for _, p := range list {
					fmt.Fprintln(w, p.Line)
				}
				return
			}
			if len(list) == 0 {
				fmt.Fprintln(w, "no passkeys")
				return
			}
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tADDED\tBY")
			for _, p := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.ID, p.Name, time.UnixMilli(p.Added).Local().Format("2006-01-02 15:04"), p.By)
			}
			tw.Flush()
		})
	case "add":
		c := newLocalCLIFlags("passkey add", why, stderr)
		build := func(rest []string) (string, any, error) {
			if len(rest) == 0 {
				return "", nil, errors.New("a line from tether passkey list --lines, or - to read it from stdin")
			}
			// the line, maybe split by the shell at its tabs, then flags
			parts := rest
			for i, a := range rest {
				if i > 0 && strings.HasPrefix(a, "-") && a != "-" { // the first is the line's id, which may start with "-"
					parts = rest[:i]
					if err := c.fs.Parse(rest[i:]); err != nil {
						return "", nil, err
					}
					if len(c.fs.Args()) > 0 {
						return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
					}
					break
				}
			}
			if len(parts) == 0 {
				return "", nil, errors.New("a line from tether passkey list --lines, or - to read it from stdin")
			}
			line := strings.Join(parts, "\t")
			if line == "-" {
				raw, err := io.ReadAll(io.LimitReader(stdin, 4096))
				if err != nil {
					return "", nil, err
				}
				line = string(raw)
			}
			return "passkey.add", map[string]any{"line": strings.TrimSpace(line)}, nil
		}
		return cliRun("passkey add", c, rest, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
			var a struct {
				Already bool `json:"already"`
			}
			_ = json.Unmarshal(res, &a)
			if a.Already {
				fmt.Fprintln(w, "already trusted")
				return
			}
			fmt.Fprintln(w, "trusted: it can approve new devices over the relay")
		})
	case "revoke":
		c := newLocalCLIFlags("passkey revoke", why, stderr)
		build := idThen(c, "passkey.revoke", func(id string) (any, error) { return map[string]any{"id": id}, nil })
		return cliRun("passkey revoke", c, rest, stdout, stderr, build, func(w io.Writer, _ json.RawMessage) {
			fmt.Fprintln(w, "revoked; devices it approved stay until tether devices revoke")
		})
	}
	fmt.Fprint(stderr, passkeyUsage)
	return 2
}
