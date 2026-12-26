package node

// What stopped in Cursor, from the agent windows themselves. Next to what
// runs, each window's script reports the loaded conversations that stand on
// an abnormal end (shapes below), with no text of them: Cursor's in-memory
// status, its abort reason, the error it keeps (kind, whether Cursor would
// retry or resume it, the ids of its buttons), how many messages the
// conversation has and when the last one came. It leaves out drafts,
// subagents, conversations that run or wait on a question, and stops older
// than two hours. A stop by hand is shape hand: the phone is told, and it
// is not resumed. Aborted ones restored from storage, which keep no abort
// reason, are left out. The window also reports the in-memory status
// of each conversation it has loaded, which rows show instead of the one
// stored (a stored "aborted" can outlive a turn that ended normally).

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/queue"
)

// Shapes of a stop.
const (
	stopMidturn    = "midturn"    // after the last user message the agent's last step is a finished tool call, thinking or empty: no closing text
	stopError      = "error"      // Cursor keeps an error for the conversation or its last step
	stopUnanswered = "unanswered" // the last step is the user's message and nothing came after it
	stopHand       = "hand"       // stopped by hand, from another device, or moved; told, never resumed
)

const (
	maxStopped  = 16  // stopped conversations the node takes from one report
	maxStatuses = 128 // in-memory statuses the node takes from one report
	maxSteps    = 1 << 24
)

// StoppedConv is a loaded conversation that stands on an abnormal end.
type StoppedConv struct {
	Conversation string     `json:"conversation"`
	Status       string     `json:"status"`
	AbortReason  string     `json:"abort_reason,omitempty"`
	Error        *StopError `json:"error,omitempty"`
	Shape        string     `json:"shape"`
	Steps        int        `json:"steps"`   // messages in the conversation: the progress signal
	LastAt       int64      `json:"last_at"` // when the last one came, Unix ms
	Background   bool       `json:"background,omitempty"`
}

// StopError is the error Cursor keeps for a stopped conversation: never its
// message body or stack. Detail is the short title, or the sentence a hook
// wrote when it blocked the turn.
type StopError struct {
	Kind          *int     `json:"kind,omitempty"` // Cursor's error kind, a number the adapter names
	Code          string   `json:"code,omitempty"` // the transport's code, such as resource_exhausted
	Retryable     bool     `json:"retryable"`
	ResumeOnRetry bool     `json:"resume_on_retry"`
	Buttons       []string `json:"buttons,omitempty"`  // ids of Cursor's own buttons on it, such as resume
	PutBack       bool     `json:"put_back,omitempty"` // it failed before any output and Cursor put the message back into the input box
	Detail        string   `json:"detail,omitempty"`   // one line, at most 160 runes
	Restored      string   `json:"restored,omitempty"` // that draft, when put back; kept for the client and never logged
}

const buttonBackgroundRetry = "retry-background-completion"

// cleanRestored keeps the draft Cursor put back into the input, and only
// then. Anything else, or a draft that could not be sent again, is dropped.
// The text is for the client; nothing here writes it to the log.
func cleanRestored(s string, putBack bool) string {
	if !putBack || strings.TrimSpace(s) == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) || len(s) > queue.MaxText {
		return ""
	}
	return s
}

// cleanDetail keeps one short line of an error's title or a hook's sentence.
func cleanDetail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	if utf8.RuneCountInString(s) > 160 {
		s = string([]rune(s)[:160])
	}
	return s
}

var (
	stopWord   = regexp.MustCompile(`^[a-z][a-z_-]{0,31}$`)
	buttonWord = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	// Cursor's abort reasons of a stop by hand, from another device, or of a
	// conversation moved elsewhere: the script leaves those out, and the node
	// never takes one either
	byHand = map[string]bool{"user": true, "remote_control": true, "migration": true}
)

// stoppedOf is what the node takes of a report's stopped list: valid
// entries, at most maxStopped, nothing it cannot read; nil when the report
// does not say.
func stoppedOf(st BridgeState) []StoppedConv {
	if st.Stopped == nil {
		return nil
	}
	out := []StoppedConv{}
	for _, s := range *st.Stopped {
		if len(out) >= maxStopped {
			break
		}
		if !validConv(s.Conversation) || !stopWord.MatchString(s.Status) || (s.AbortReason != "" && !stopWord.MatchString(s.AbortReason)) ||
			s.Steps < 0 || s.Steps > maxSteps || s.LastAt <= 0 {
			continue
		}
		switch s.Shape {
		case stopMidturn, stopUnanswered:
			s.Error = nil
		case stopHand:
			if s.Error != nil {
				e := *s.Error
				e.Kind, e.Code, e.Buttons = nil, "", nil
				e.Detail = cleanDetail(e.Detail)
				e.Restored = cleanRestored(e.Restored, e.PutBack)
				if !e.PutBack || e.Restored == "" {
					s.Error = nil
				} else {
					s.Error = &e
				}
			}
		case stopError:
			if s.Error == nil {
				continue
			}
			e := *s.Error
			if e.Kind != nil && (*e.Kind < 0 || *e.Kind > 1000) {
				e.Kind = nil
			}
			if !stopWord.MatchString(e.Code) {
				e.Code = ""
			}
			var buttons []string
			for _, b := range e.Buttons {
				if buttonWord.MatchString(b) && len(buttons) < 8 && !slices.Contains(buttons, b) {
					buttons = append(buttons, b)
				}
			}
			e.Buttons = buttons
			e.Detail = cleanDetail(e.Detail)
			e.Restored = cleanRestored(e.Restored, e.PutBack)
			s.Error = &e
		default:
			continue
		}
		out = append(out, s)
	}
	return out
}

// statusesOf is what the node takes of a report's in-memory statuses.
func statusesOf(st BridgeState) map[string]string {
	if st.Statuses == nil {
		return nil
	}
	out := make(map[string]string, min(len(st.Statuses), maxStatuses))
	for conv, status := range st.Statuses {
		if len(out) >= maxStatuses {
			break
		}
		if validConv(conv) && stopWord.MatchString(status) {
			out[conv] = status
		}
	}
	return out
}

// noteStops records what window c's report says stopped there and the
// statuses of what it has loaded (nil: it does not say).
func (n *Node) noteStops(c *bridgeConn, stops []StoppedConv, statuses map[string]string) {
	if stops != nil {
		stops = slices.DeleteFunc(slices.Clone(stops), func(s StoppedConv) bool { return finishedNotice(c.hello.Version, s) })
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	w := n.windowRuns[c.id]
	if w == nil {
		return
	}
	w.stops, w.statuses = nil, statuses
	if stops != nil {
		w.stops = make(map[string]StoppedConv, len(stops))
		for _, s := range stops {
			w.stops[s.Conversation] = s
		}
	}
}

// finishedNotice: a turn Cursor finished that keeps a notice of its own
// (such as the model it switched to after a safety filter) and offers no
// resume. Not a stop; scripts older than the one that leaves it out still
// report it.
func finishedNotice(version string, s StoppedConv) bool {
	e := s.Error
	if s.Shape != stopError || s.Status != "completed" || e == nil || e.Kind == nil || e.PutBack || e.ResumeOnRetry || len(e.Buttons) > 0 {
		return false
	}
	a, ok := adapters.For(version)
	if !ok || a.ErrorKind == nil {
		return false
	}
	name, _ := a.ErrorKind(*e.Kind)
	return name == "CUSTOM_MESSAGE"
}

// stopsLocked is every window's stopped conversations; a conversation two
// windows report is the one with more messages. said: some window says.
func (n *Node) stopsLocked() (map[string]StoppedConv, bool) {
	out := map[string]StoppedConv{}
	said := false
	for _, w := range n.windowRuns {
		if w.stops == nil {
			continue
		}
		said = true
		for conv, s := range w.stops {
			if have, ok := out[conv]; !ok || s.Steps > have.Steps {
				out[conv] = s
			}
		}
	}
	return out, said
}

// stopOf is the stop a window reports for conv.
func (n *Node) stopOf(conv string) (StoppedConv, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	stops, _ := n.stopsLocked()
	s, ok := stops[conv]
	return s, ok
}

// windowStatusLocked is the in-memory status a window reports for conv, ""
// when none has it loaded.
func (n *Node) windowStatusLocked(conv string) string {
	for _, w := range n.windowRuns {
		if s := w.statuses[conv]; s != "" {
			return s
		}
	}
	return ""
}
