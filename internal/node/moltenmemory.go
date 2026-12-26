package node

import (
	"encoding/json"
	"path/filepath"
	"sync"

	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/fsutil"
)

const (
	moltenMemPerConv  = 24
	moltenMemTotal    = 200
	moltenMemFileName = "molten-memory.json"
)

// moltenAnswerArgs is what was chosen, in the shape placeAskDraft takes.
type moltenAnswerArgs struct {
	Answers map[string][]string `json:"answers,omitempty"`
	Other   map[string]string   `json:"other,omitempty"`
	Skip    bool                `json:"skip,omitempty"`
}

// moltenRemembered is one answered Molten question. Row is the session's
// head when it was answered: the question's row is the newest one at or
// before it. A record without one has no place and is not drawn.
type moltenRemembered struct {
	Conversation string           `json:"conversation"`
	Card         string           `json:"card"`
	Ask          *CursorAsk       `json:"ask"`
	Args         moltenAnswerArgs `json:"args"`
	Row          int64            `json:"row,omitempty"`
}

// moltenStopMark is how one turn ended, when tether stopped it or the
// daemon's list said it was interrupted. Row is the session's head when it
// stopped: the page draws the mark before the first message at or past it.
// A mark without one has no place and is not drawn.
type moltenStopMark struct {
	Conversation string `json:"conversation"`
	Turn         string `json:"turn,omitempty"`
	Reason       string `json:"reason"`
	Row          int64  `json:"row,omitempty"`
}

type moltenMemFile struct {
	Answers []moltenRemembered `json:"answers"`
	Stops   []moltenStopMark   `json:"stops"`
}

// moltenMem is the node's copy of molten-memory.json. The file is mode 0600
// in the node state directory. Records are capped per conversation and in
// total; a conversation that leaves the daemon's list drops its records.
type moltenMem struct {
	mu     sync.Mutex
	loaded bool
	rec    moltenMemFile
}

func (n *Node) moltenMemPath() string {
	if n.cfg.Paths.State == "" {
		return ""
	}
	return filepath.Join(n.cfg.Paths.State, moltenMemFileName)
}

func (n *Node) loadMoltenMem(m *moltenMem) {
	if m.loaded {
		return
	}
	m.loaded = true
	path := n.moltenMemPath()
	if path == "" {
		return
	}
	raw, err := readCappedFile(path)
	if err != nil || len(raw) > maxReadFile {
		return
	}
	_ = json.Unmarshal(raw, &m.rec)
}

func (n *Node) saveMoltenMem(m *moltenMem) {
	path := n.moltenMemPath()
	if path == "" {
		return
	}
	raw, err := json.Marshal(m.rec)
	if err != nil {
		return
	}
	if err := fsutil.WriteFileAtomic(path, raw, 0o600); err != nil && n.log != nil {
		n.log.Warn("molten memory", "err", err.Error())
	}
}

func (n *Node) rememberMoltenAnswer(conv, card string, ask *CursorAsk, args moltenAnswerArgs) {
	if conv == "" || card == "" || ask == nil {
		return
	}
	copied := *ask
	var row int64
	if r := n.moltenReader(); r != nil {
		row = r.LastRowID(n.ctx, conv)
	}
	m := &n.moltenMem
	m.mu.Lock()
	defer m.mu.Unlock()
	n.loadMoltenMem(m)
	next := make([]moltenRemembered, 0, len(m.rec.Answers)+1)
	for _, a := range m.rec.Answers {
		if a.Conversation == conv && a.Card == card {
			continue
		}
		next = append(next, a)
	}
	next = append(next, moltenRemembered{Conversation: conv, Card: card, Ask: &copied, Args: args, Row: row})
	m.rec.Answers = capMoltenAnswers(next)
	n.saveMoltenMem(m)
}

func (n *Node) noteMoltenStop(conv, turn, reason string) {
	if conv == "" || reason == "" {
		return
	}
	var row int64
	if r := n.moltenReader(); r != nil {
		row = r.LastRowID(n.ctx, conv)
	}
	m := &n.moltenMem
	m.mu.Lock()
	defer m.mu.Unlock()
	n.loadMoltenMem(m)
	for _, s := range m.rec.Stops {
		if s.Conversation == conv && s.Turn == turn && s.Reason == reason {
			return
		}
	}
	m.rec.Stops = append(m.rec.Stops, moltenStopMark{Conversation: conv, Turn: turn, Reason: reason, Row: row})
	m.rec.Stops = capMoltenStops(m.rec.Stops)
	n.saveMoltenMem(m)
}

func (n *Node) dropMoltenMemory(conv string) {
	if conv == "" {
		return
	}
	m := &n.moltenMem
	m.mu.Lock()
	defer m.mu.Unlock()
	n.loadMoltenMem(m)
	answers := make([]moltenRemembered, 0, len(m.rec.Answers))
	for _, a := range m.rec.Answers {
		if a.Conversation != conv {
			answers = append(answers, a)
		}
	}
	stops := make([]moltenStopMark, 0, len(m.rec.Stops))
	for _, s := range m.rec.Stops {
		if s.Conversation != conv {
			stops = append(stops, s)
		}
	}
	if len(answers) == len(m.rec.Answers) && len(stops) == len(m.rec.Stops) {
		return
	}
	m.rec.Answers, m.rec.Stops = answers, stops
	n.saveMoltenMem(m)
}

func (n *Node) moltenMemory(conv string) ([]moltenRemembered, []moltenStopMark) {
	m := &n.moltenMem
	m.mu.Lock()
	defer m.mu.Unlock()
	n.loadMoltenMem(m)
	var answers []moltenRemembered
	for _, a := range m.rec.Answers {
		if a.Conversation == conv {
			answers = append(answers, a)
		}
	}
	var stops []moltenStopMark
	for _, s := range m.rec.Stops {
		if s.Conversation == conv {
			stops = append(stops, s)
		}
	}
	return answers, stops
}

func (n *Node) fillMoltenMemory(id string, out *cursorPage) {
	if out == nil || out.Source != "molten" {
		return
	}
	switch n.moltenSurface() {
	case molten.SurfaceMolten, molten.SurfaceMoltenHint:
	default:
		return
	}
	answers, stops := n.moltenMemory(id)
	if len(answers) > 0 {
		out.Answered = answers
	}
	if len(stops) > 0 {
		out.Stops = stops
	}
}

func capMoltenAnswers(in []moltenRemembered) []moltenRemembered {
	counts := map[string]int{}
	for _, a := range in {
		counts[a.Conversation]++
	}
	seen := map[string]int{}
	out := make([]moltenRemembered, 0, len(in))
	for _, a := range in {
		seen[a.Conversation]++
		extra := counts[a.Conversation] - moltenMemPerConv
		if extra > 0 && seen[a.Conversation] <= extra {
			continue
		}
		out = append(out, a)
	}
	for len(out) > moltenMemTotal {
		conv := out[0].Conversation
		kept := make([]moltenRemembered, 0, len(out))
		for _, a := range out {
			if a.Conversation != conv {
				kept = append(kept, a)
			}
		}
		out = kept
	}
	return out
}

func capMoltenStops(in []moltenStopMark) []moltenStopMark {
	counts := map[string]int{}
	for _, s := range in {
		counts[s.Conversation]++
	}
	seen := map[string]int{}
	out := make([]moltenStopMark, 0, len(in))
	for _, s := range in {
		seen[s.Conversation]++
		extra := counts[s.Conversation] - moltenMemPerConv
		if extra > 0 && seen[s.Conversation] <= extra {
			continue
		}
		out = append(out, s)
	}
	for len(out) > moltenMemTotal {
		conv := out[0].Conversation
		kept := make([]moltenStopMark, 0, len(out))
		for _, s := range out {
			if s.Conversation != conv {
				kept = append(kept, s)
			}
		}
		out = kept
	}
	return out
}
