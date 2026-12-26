package node

import (
	"slices"
	"strings"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Terminals a Cursor agent left running in the background: the shell calls
// Cursor lists as "N Terminal" above the prompt. An agent window reports
// them whether the conversation still runs or not; the node passes them to
// the clients watching that conversation (with each read, and as an event
// when they change) and never writes them down: not in the event store, not
// in the log.

// CursorTerminal is one shell call still running in the background.
type CursorTerminal struct {
	Conversation string `json:"conversation"`
	ID           string `json:"id,omitempty"` // the tool call's id
	Description  string `json:"description,omitempty"`
	Command      string `json:"command,omitempty"`
	StartedAt    int64  `json:"started_at,omitempty"` // Unix ms
	// Args are the call's arguments as the script reports them; read into
	// Description and Command and not kept.
	Args map[string]string `json:"args,omitempty"`
}

const (
	maxCursorTerminals = 16
	maxTerminalText    = 300 // runes of a description or a command
)

// cursorTerminalsOf is the part of a window's report the node takes: valid
// conversation ids, a command each, bounded counts and text.
func cursorTerminalsOf(in []CursorTerminal) []CursorTerminal {
	var out []CursorTerminal
	for _, t := range in {
		if len(out) >= maxCursorTerminals {
			break
		}
		if !validConv(t.Conversation) || (t.ID != "" && !askID(t.ID)) {
			continue
		}
		desc := t.Args["description"]
		if desc == "" {
			desc = t.Args["commandDescription"]
		}
		cmd := terminalText(t.Args["command"])
		if cmd == "" {
			continue
		}
		at := t.StartedAt
		if at < 0 {
			at = 0
		}
		out = append(out, CursorTerminal{Conversation: t.Conversation, ID: t.ID, Description: terminalText(desc), Command: cmd, StartedAt: at})
	}
	return out
}

// terminalText is s on one line, cut at maxTerminalText runes.
func terminalText(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > maxTerminalText {
		return string(r[:maxTerminalText])
	}
	return s
}

// cursorTerminals are the terminals conv runs, as the windows report them.
func (n *Node) cursorTerminals(conv string) []CursorTerminal {
	out := []CursorTerminal{}
	seen := map[string]bool{}
	for _, w := range n.br.list() {
		for _, t := range w.snapshot().Terminals {
			k := t.ID
			if k == "" {
				k = t.Command + "\x00" + t.Description
			}
			if t.Conversation == conv && !seen[k] {
				seen[k] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// terminalConvs: the conversations ts names.
func terminalConvs(ts []CursorTerminal) map[string]bool {
	out := map[string]bool{}
	for _, t := range ts {
		out[t.Conversation] = true
	}
	return out
}

// onTerminals tells the clients watching a conversation its terminals when
// a window's report changed them; the event goes to the watchers only.
func (n *Node) onTerminals(prev, st BridgeState) {
	if len(prev.Terminals) == 0 && len(st.Terminals) == 0 {
		return
	}
	convs := terminalConvs(prev.Terminals)
	for k := range terminalConvs(st.Terminals) {
		convs[k] = true
	}
	ids := make([]string, 0, len(convs))
	for k := range convs {
		ids = append(ids, k)
	}
	slices.Sort(ids)
	of := func(ts []CursorTerminal, conv string) []CursorTerminal {
		return slices.DeleteFunc(slices.Clone(ts), func(t CursorTerminal) bool { return t.Conversation != conv })
	}
	same := func(a, b CursorTerminal) bool {
		return a.Conversation == b.Conversation && a.ID == b.ID && a.Description == b.Description && a.Command == b.Command && a.StartedAt == b.StartedAt
	}
	for _, conv := range ids {
		if slices.EqualFunc(of(prev.Terminals, conv), of(st.Terminals, conv), same) {
			continue
		}
		ev, err := protocol.NewEvent(protocol.EventConversation, conv, n.now().UnixMilli(), map[string]any{"type": "cursor_terminals", "terminals": n.cursorTerminals(conv)})
		if err != nil {
			continue
		}
		n.Hub.Publish(ev)
	}
}
