package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const shareUsage = `usage:
  tether share create --conversation ID [--host cursor|codex|kiro|dsh]
                      [--history 10|30|50|all|none|N] [--mode send|approve|read]
                      [--expires 1h|24h|7d|never]
  tether share list   [--conversation ID]
  tether share revoke ID
`

func cmdShare(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, shareUsage)
		return 2
	}
	verb := args[0]
	switch verb {
	case "create":
		c := newCLIFlags("share create", stderr)
		host := c.fs.String("host", "cursor", "the host of the conversation (cursor, codex, kiro, dsh, antigravity)")
		conv := c.fs.String("conversation", "", "conversation id")
		history := c.fs.String("history", "30", "how much history: 10, 30, 50, all, none, or 1–10000")
		mode := c.fs.String("mode", "read", "send, approve, or read")
		expires := c.fs.String("expires", "24h", "1h, 24h, 7d, or never")
		build := func(rest []string) (string, any, error) {
			if len(rest) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
			}
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			a := map[string]any{"host": *host, "conversation": *conv, "mode": *mode, "expires": *expires}
			switch h := strings.TrimSpace(*history); h {
			case "all", "none", "10", "30", "50", "":
				if h != "" {
					a["history"] = h
				}
			default:
				n, err := strconv.Atoi(h)
				if err != nil || n < 1 || n > 10000 {
					return "", nil, errors.New("--history must be 10, 30, 50, all, none, or 1–10000")
				}
				a["history"] = n
			}
			return "share.create", a, nil
		}
		return cliRun("share create", c, args[1:], stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
			var out struct {
				ID          string `json:"id"`
				Link        string `json:"link"`
				FromRowID   int64  `json:"from_rowid"`
				Fingerprint string `json:"fingerprint"`
				ExpiresAt   int64  `json:"expires_at"`
			}
			_ = json.Unmarshal(res, &out)
			fmt.Fprintf(w, "id\t%s\n", out.ID)
			fmt.Fprintf(w, "from_rowid\t%d\n", out.FromRowID)
			fmt.Fprintf(w, "fingerprint\t%s\n", out.Fingerprint)
			if out.ExpiresAt > 0 {
				fmt.Fprintf(w, "expires\t%s\n", time.Unix(out.ExpiresAt, 0).Local().Format("2006-01-02 15:04"))
			} else {
				fmt.Fprintln(w, "expires\tnever")
			}
			fmt.Fprintln(w, out.Link)
		})
	case "list":
		c := newCLIFlags("share list", stderr)
		conv := c.fs.String("conversation", "", "only this conversation")
		build := func(rest []string) (string, any, error) {
			if len(rest) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
			}
			a := map[string]any{}
			if *conv != "" {
				a["conversation"] = *conv
			}
			return "share.list", a, nil
		}
		return cliRun("share list", c, args[1:], stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
			var list []struct {
				ID           string `json:"id"`
				Host         string `json:"host"`
				Conversation string `json:"conversation"`
				Mode         string `json:"mode"`
				Guests       int    `json:"guests"`
				FromRowID    int64  `json:"from_rowid"`
				ExpiresAt    int64  `json:"expires_at"`
				Created      int64  `json:"created"`
			}
			_ = json.Unmarshal(res, &list)
			if len(list) == 0 {
				fmt.Fprintln(w, "no shares")
				return
			}
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tHOST\tCONVERSATION\tMODE\tGUESTS\tEXPIRES")
			for _, s := range list {
				exp := "never"
				if s.ExpiresAt > 0 {
					exp = time.Unix(s.ExpiresAt, 0).Local().Format("2006-01-02 15:04")
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", s.ID, s.Host, s.Conversation, s.Mode, s.Guests, exp)
			}
			tw.Flush()
		})
	case "revoke":
		c := newCLIFlags("share revoke", stderr)
		build := func(rest []string) (string, any, error) {
			if len(rest) != 1 {
				return "", nil, errors.New("share id required")
			}
			return "share.revoke", map[string]any{"id": rest[0]}, nil
		}
		return cliRun("share revoke", c, args[1:], stdout, stderr, build, func(w io.Writer, _ json.RawMessage) {
			fmt.Fprintln(w, "revoked")
		})
	default:
		fmt.Fprint(stderr, shareUsage)
		return 2
	}
}
