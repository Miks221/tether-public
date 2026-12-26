// Package setup is the computer-side work behind `tether setup`: asking
// before a change, editing node.toml without dropping comments, and
// installing the startup service. Tests inject the reader, the runner
// and the paths; nothing here calls launchctl or schtasks on its own.
package setup

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
	"sync"
)

// IsTerminal reports whether r is an OS file in character-device mode,
// the same check the rest of the CLI uses.
func IsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// Prompter reads one answer at a time. Yes confirms every question without
// reading. A non-terminal reader skips every question. Term, when set,
// replaces IsTerminal (tests force either answer).
type Prompter struct {
	In   io.Reader
	Out  io.Writer
	Yes  bool
	Term func(io.Reader) bool

	once  sync.Once
	lines chan string
	drop  chan chan struct{}
}

// Terminal reports whether questions should be read from In.
func (p *Prompter) Terminal() bool {
	if p == nil {
		return false
	}
	if p.Term != nil {
		return p.Term(p.In)
	}
	return IsTerminal(p.In)
}

// Confirm prints q. Yes answers yes. A non-terminal reader answers no
// without reading. Otherwise only a line whose trimmed text is y is yes.
func (p *Prompter) Confirm(q string) (bool, error) {
	w := p.writer()
	if p.Yes {
		fmtLine(w, q)
		fmtLine(w, "yes (--yes)")
		return true, nil
	}
	if !p.Terminal() {
		return false, nil
	}
	p.DiscardAhead()
	fmtLine(w, q)
	fmtLine(w, "answer y to do this, anything else skips it")
	line, ok := p.Next(context.Background())
	if !ok {
		return false, nil
	}
	return strings.TrimSpace(line) == "y", nil
}

// Next returns the next input line. ok is false at EOF or when ctx ends.
func (p *Prompter) Next(ctx context.Context) (string, bool) {
	p.start()
	select {
	case <-ctx.Done():
		return "", false
	case line, ok := <-p.lines:
		return line, ok
	}
}

// Lines is the input channel when Terminal is true, otherwise nil.
// Relay wait uses it so Enter can arrive between polls.
func (p *Prompter) Lines() <-chan string {
	if !p.Terminal() {
		return nil
	}
	p.start()
	return p.lines
}

// DiscardAhead drops input that arrived before the next question.
// Keypresses during a wait stay buffered and would otherwise answer it.
func (p *Prompter) DiscardAhead() {
	if p == nil || !p.Terminal() {
		return
	}
	p.start()
	if p.drop != nil {
		ack := make(chan struct{})
		p.drop <- ack
		<-ack
	}
	p.drainQueued()
}

func (p *Prompter) start() {
	p.once.Do(func() {
		p.lines = make(chan string, 32)
		in := p.In
		if in == nil {
			in = os.Stdin
			p.In = in
		}
		if f, ok := in.(*os.File); ok && pollableFile(f) {
			p.drop = make(chan chan struct{})
			go readOSFile(p, f)
			return
		}
		go p.readGeneric(in)
	})
}

func (p *Prompter) readGeneric(in io.Reader) {
	defer close(p.lines)
	br := bufio.NewReader(in)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			p.lines <- strings.TrimRight(line, "\r\n")
		}
		if err != nil {
			return
		}
	}
}

func (p *Prompter) drainQueued() {
	if p == nil || p.lines == nil {
		return
	}
	for {
		select {
		case _, ok := <-p.lines:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (p *Prompter) writer() io.Writer {
	if p == nil || p.Out == nil {
		return io.Discard
	}
	return p.Out
}

func fmtLine(w io.Writer, s string) {
	_, _ = io.WriteString(w, s)
	_, _ = io.WriteString(w, "\n")
}
