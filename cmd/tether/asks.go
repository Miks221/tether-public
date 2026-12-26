package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Miks221/tether-public/internal/node"
)

// pendingPage is what printAsks reads from any host's conversation.read.
type pendingPage struct {
	Asks []struct {
		ToolCallID string `json:"tool_call_id"`
		Kind       string `json:"kind"`
		Tool       string `json:"tool"`
		Title      string `json:"title"`
		Detail     string `json:"detail"`
		Shortened  bool   `json:"shortened"`
		Truncated  bool   `json:"truncated"`
		Oversize   bool   `json:"oversize"`
		Options    []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"options"`
		Questions []struct {
			ID      string `json:"id"`
			Prompt  string `json:"prompt"`
			Other   bool   `json:"other"`
			Options []struct {
				ID    string `json:"id"`
				Label string `json:"label"`
			} `json:"options"`
		} `json:"questions"`
	} `json:"asks"`
	Interactions []struct {
		Card      string   `json:"card"`
		Kind      string   `json:"kind"`
		Title     string   `json:"title"`
		Actions   []string `json:"actions"`
		LocalOnly bool     `json:"local_only"`
		Fields    []struct {
			Label string          `json:"label"`
			Value json.RawMessage `json:"value"`
		} `json:"fields"`
	} `json:"interactions"`
	Origin *struct {
		Host  string `json:"host"`
		Title string `json:"title"`
	} `json:"origin"`
	Delegation map[string]struct {
		Delegable bool   `json:"delegable"`
		Token     string `json:"token"`
	} `json:"delegation"`
}

// shellQuote is s as one single-quoted shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(printable(s), "'", `'\''`) + "'"
}

// printLines prints s under label, each line of it indented as the first.
func printLines(w io.Writer, indent, label, s string) {
	for i, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		switch {
		case i > 0 && label != "":
			fmt.Fprintf(w, "%s  %s\n", indent, printable(line))
		case label != "":
			fmt.Fprintf(w, "%s%s: %s\n", indent, printable(label), printable(line))
		default:
			fmt.Fprintf(w, "%s%s\n", indent, printable(line))
		}
	}
}

// fieldText is a card field's value as text: a string as it is, anything
// else as compact JSON.
func fieldText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}

// printAsks lists the cards conv waits on with the command that answers
// each. In a conversation an agent started, a card that agent may not
// answer gets no command, and one it may gets its token when read here.
func printAsks(w io.Writer, host, conv string, res json.RawMessage) {
	var p pendingPage
	if json.Unmarshal(res, &p) != nil || len(p.Asks)+len(p.Interactions) == 0 {
		return
	}
	fmt.Fprintln(w, "\nwaiting on you:")
	if p.Origin != nil {
		if p.Origin.Title != "" {
			fmt.Fprintf(w, "  started from a %s conversation: %s\n", printable(p.Origin.Host), printable(oneLine(p.Origin.Title)))
		} else {
			fmt.Fprintf(w, "  started from a %s conversation\n", printable(p.Origin.Host))
		}
	}
	// commands is false for a card only the phone may answer.
	commands := func(id string) (bool, string) {
		g := p.Delegation[id]
		if p.Origin != nil && !g.Delegable {
			fmt.Fprintln(w, "    only on the phone")
			return false, ""
		}
		if g.Token != "" {
			return true, " --token " + shellQuote(g.Token)
		}
		return true, ""
	}
	c := shellQuote(conv)
	for _, a := range p.Asks {
		id := shellQuote(a.ToolCallID)
		fmt.Fprintf(w, "  %s %s %s\n", id, printable(a.Kind), printable(oneLine(a.Title)))
		if a.Tool != "" {
			printLines(w, "    ", "tool", a.Tool)
		}
		if a.Detail != "" {
			printLines(w, "    ", "", a.Detail)
		}
		// a card cut or left out takes a refusal only, from here
		refuseOnly := a.Shortened || a.Oversize || host == "cursor" && a.Truncated
		switch {
		case a.Oversize:
			fmt.Fprintln(w, "    too long to show here: read it on the computer")
		case a.Shortened || a.Truncated:
			fmt.Fprintln(w, "    cut to fit: this is not all of it")
		}
		ok, tok := commands(a.ToolCallID)
		if !ok {
			continue
		}
		// a form --pick cannot answer whole (a question without options, an id it cannot name) is
		// answered on the phone; skipping still works from here
		named := true
		for _, q := range a.Questions {
			named = named && len(q.Options) > 0
			for _, o := range q.Options {
				named = named && node.PickWords(q.ID, o.ID)
			}
		}
		switch {
		case (refuseOnly || !named) && host == "cursor":
			// a Cursor form has no options of its own: skipping is its refusal
			fmt.Fprintf(w, "      tether ask --conversation %s --tool-call %s --skip%s\n", c, id, tok)
		case refuseOnly:
			for _, o := range a.Options {
				if strings.HasPrefix(o.Kind, "reject") {
					fmt.Fprintf(w, "      tether %s answer --conversation %s --request %s --option %s%s  # %s\n", host, c, id, shellQuote(o.ID), tok, printable(oneLine(o.Name)))
				}
			}
		case host == "cursor":
			if cmd, skip, ok := cursorFormCommand(c, id, tok, a.Questions); ok {
				for _, q := range a.Questions {
					fmt.Fprintf(w, "    %s\n", printable(oneLine(q.Prompt)))
					for _, o := range q.Options {
						fmt.Fprintf(w, "      %s  %s\n", printable(o.ID), printable(oneLine(o.Label)))
					}
				}
				fmt.Fprintf(w, "      %s\n", cmd)
				fmt.Fprintf(w, "      %s\n", skip)
				break
			}
			for _, q := range a.Questions {
				fmt.Fprintf(w, "    %s\n", printable(oneLine(q.Prompt)))
				for _, o := range q.Options {
					fmt.Fprintf(w, "      tether ask --conversation %s --tool-call %s --pick %s%s  # %s\n", c, id, shellQuote(q.ID+"="+o.ID), tok, printable(oneLine(o.Label)))
				}
			}
			fmt.Fprintf(w, "      tether ask --conversation %s --tool-call %s --skip%s\n", c, id, tok)
		case host == "codex" && a.Kind == "question" && len(a.Questions) > 0:
			for i, q := range a.Questions {
				fmt.Fprintf(w, "    %d. %s\n", i+1, printable(oneLine(q.Prompt)))
				if q.Other {
					fmt.Fprintln(w, "      free text allowed")
				} else {
					fmt.Fprintln(w, "      choose one option only")
				}
				for _, o := range q.Options {
					fmt.Fprintf(w, "      %s  %s\n", printable(o.ID), printable(oneLine(o.Label)))
				}
			}
			fmt.Fprintln(w, `    in order: {"option_ids":["1"]} or {"text":"…"} when allowed`)
			fmt.Fprintf(w, "      tether codex answer --conversation %s --request %s --answers '[…]'%s\n", c, id, tok)
		case a.Kind == "question" || host == "dsh" && len(a.Options) == 0:
			for _, o := range a.Options {
				fmt.Fprintf(w, "    suggested: %s\n", printable(oneLine(o.Name)))
			}
			fmt.Fprintf(w, "      tether %s answer --conversation %s --request %s --text '…'%s\n", host, c, id, tok)
		default:
			for _, o := range a.Options {
				opt := o.ID
				if opt == "" {
					opt = o.Name
				}
				fmt.Fprintf(w, "      tether %s answer --conversation %s --request %s --option %s%s  # %s\n", host, c, id, shellQuote(opt), tok, printable(oneLine(o.Name)))
			}
		}
	}
	for _, it := range p.Interactions {
		id := shellQuote(it.Card)
		fmt.Fprintf(w, "  %s %s %s\n", id, printable(it.Kind), printable(oneLine(it.Title)))
		for _, f := range it.Fields {
			printLines(w, "    ", f.Label, fieldText(f.Value))
		}
		if it.LocalOnly {
			fmt.Fprintln(w, "    only on the computer: too long to show here")
			continue
		}
		ok, tok := commands(it.Card)
		if !ok {
			continue
		}
		for _, act := range it.Actions {
			if act == "approve" || act == "reject" {
				fmt.Fprintf(w, "      tether answer --conversation %s --card %s --action %s%s\n", c, id, act, tok)
			}
		}
	}
}

// cursorFormCommand is one tether ask line with a --pick for every
// question, its option left open, when the form has more than one question
// and each has an option. A single question, or one with no option, is left
// to one command per option.
func cursorFormCommand(conv, id, tok string, questions []struct {
	ID      string `json:"id"`
	Prompt  string `json:"prompt"`
	Other   bool   `json:"other"`
	Options []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"options"`
}) (cmd, skip string, ok bool) {
	if len(questions) < 2 {
		return "", "", false
	}
	var b strings.Builder
	b.WriteString("tether ask --conversation " + conv + " --tool-call " + id)
	for _, q := range questions {
		if len(q.Options) == 0 {
			return "", "", false
		}
		b.WriteString(" --pick " + shellQuote(q.ID+"="+node.FormOpen))
	}
	b.WriteString(tok)
	return b.String(), "tether ask --conversation " + conv + " --tool-call " + id + " --skip" + tok, true
}
