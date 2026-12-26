// Package molten recognises which Agents Window a Cursor version is showing
// (the built-in Glass window or the separate Molten window), decides when
// Molten's control plane may take writes, and finds the Molten daemon's
// directory and endpoint. It holds shapes and mechanics only: every Cursor
// name, marker and pattern comes from the Spec a version package registers.
package molten

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Verdict is what a decision line of Cursor's main log says the Agents
// Window opens.
type Verdict string

const (
	VerdictNone     Verdict = ""
	VerdictMolten   Verdict = "molten"   // the Molten window opens
	VerdictBuiltin  Verdict = "builtin"  // the built-in window opens
	VerdictStopping Verdict = "stopping" // Molten stops: the mode no longer picks it
	VerdictFailed   Verdict = "failed"   // Molten failed to start; the built-in window opens
)

// LogRule turns a tagged main-log line into a verdict.
type LogRule struct {
	Verdict Verdict
	Pattern *regexp.Regexp
}

// RootPrefix is one family of daemon directories under the home directory:
// a directory whose name starts with Prefix, directly under home when
// Parent is empty, else under home/Parent.
type RootPrefix struct {
	Parent string
	Prefix string
}

// RootLayout names the daemon's directory and endpoint.
type RootLayout struct {
	Base              []string     // the default root under home, before the data-folder suffix
	DefaultDataFolder string       // the product's dataFolderName that adds no suffix
	Accept            []RootPrefix // where a daemon root may live; also the exit guard's candidates
	Backends          string       // subdirectory holding non-default backends' roots
	Sessions          string       // directory in a root holding one directory per conversation
	Socket            string       // Unix socket file in the root
	PipePrefix        string       // Windows pipe name prefix
	PipeHashLen       int          // hex digits of the root's SHA-256 in the pipe name
}

// Spec is what a Cursor version registers for Molten.
type Spec struct {
	RendererArgs []string  // command-line arguments marking a Molten renderer; any one is enough
	LogTag       string    // the tag every decision line of the main log carries
	LogRules     []LogRule // first match wins; each pattern anchored with ^
	Root         RootLayout
}

var knownVerdicts = []Verdict{VerdictMolten, VerdictBuiltin, VerdictStopping, VerdictFailed}

// Validate reports the first thing missing or malformed in s.
func (s *Spec) Validate() error {
	if s == nil {
		return errors.New("molten spec: missing")
	}
	if len(s.RendererArgs) == 0 {
		return errors.New("molten spec: no renderer arguments")
	}
	for _, a := range s.RendererArgs {
		if !strings.HasPrefix(a, "--") || len(a) < 3 || strings.ContainsAny(a, " \t=\"") {
			return fmt.Errorf("molten spec: renderer argument %q is not a --flag", a)
		}
	}
	if strings.TrimSpace(s.LogTag) == "" {
		return errors.New("molten spec: no log tag")
	}
	seen := map[Verdict]bool{}
	for _, r := range s.LogRules {
		if r.Pattern == nil {
			return fmt.Errorf("molten spec: rule %q has no pattern", r.Verdict)
		}
		if !anchored(r.Pattern) {
			return fmt.Errorf("molten spec: rule %q must be anchored with ^ at the line start", r.Verdict)
		}
		if !isKnownVerdict(r.Verdict) {
			return fmt.Errorf("molten spec: unknown verdict %q", r.Verdict)
		}
		seen[r.Verdict] = true
	}
	for _, v := range knownVerdicts {
		if !seen[v] {
			return fmt.Errorf("molten spec: no rule for %q", v)
		}
	}
	return s.Root.validate()
}

func (l RootLayout) validate() error {
	plain := func(s string) bool {
		return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`+"\x00")
	}
	if len(l.Base) == 0 {
		return errors.New("molten spec: no daemon root")
	}
	for _, seg := range l.Base {
		if !plain(seg) {
			return fmt.Errorf("molten spec: root segment %q", seg)
		}
	}
	if len(l.Accept) == 0 {
		return errors.New("molten spec: no accepted root names")
	}
	for _, p := range l.Accept {
		if !plain(p.Prefix) || (p.Parent != "" && !plain(p.Parent)) {
			return fmt.Errorf("molten spec: accepted root %+v", p)
		}
	}
	if !l.accepts(l.Base, false) {
		return errors.New("molten spec: the default root is not an accepted name")
	}
	if !plain(l.DefaultDataFolder) || !plain(l.Backends) || !plain(l.Socket) || !plain(l.PipePrefix) {
		return errors.New("molten spec: data folder, backends, socket and pipe prefix must be plain names")
	}
	if !plain(l.Sessions) {
		return fmt.Errorf("molten spec: sessions directory %q must be one plain name", l.Sessions)
	}
	if l.PipeHashLen < 1 || l.PipeHashLen > 64 {
		return fmt.Errorf("molten spec: pipe hash length %d", l.PipeHashLen)
	}
	return nil
}

// leadingFlags is a flag group such as (?i) at the start of a pattern.
var leadingFlags = regexp.MustCompile(`^\(\?[a-zA-Z]+\)`)

// anchored: the pattern, after any leading flag group, starts with ^.
func anchored(re *regexp.Regexp) bool {
	src := leadingFlags.ReplaceAllString(re.String(), "")
	return strings.HasPrefix(src, "^")
}

func isKnownVerdict(v Verdict) bool {
	for _, k := range knownVerdicts {
		if v == k {
			return true
		}
	}
	return false
}
