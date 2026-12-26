// Package kiro reads and drives Kiro's agent (the engine behind Agent Focus
// and the IDE's chat).
//
// History is read from Kiro's session store: <home>/sessions/<workspace
// hash>/.index/index.json lists a workspace's sessions, and
// sess_<uuid>/messages.jsonl holds one event per line. Both are opened
// read-only.
//
// Live control goes through the AgentMuxServer each Kiro window's extension
// host runs on 127.0.0.1: an Agent Client Protocol (JSON-RPC) WebSocket that
// Agent Focus itself is a client of. Its port and token are only in Kiro's
// memory; tether's Kiro bridge extension reads them with the
// kiro.agentRegistry.getAgentEndpoints command and hands them to the node.
package kiro

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
)

// Paths locate one user's Kiro.
type Paths struct {
	Home       string // ~/.kiro; sessions live in Home/sessions
	Executable string // Kiro's command line (installs and removes extensions); "" when not found
}

// Discover fills in defaults: home ~/.kiro, and the command line of the
// standard install.
func Discover(home, executable string) Paths {
	p := Paths{Home: home, Executable: executable}
	if p.Home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			p.Home = filepath.Join(h, ".kiro")
		}
	}
	if p.Executable == "" {
		p.Executable = defaultExecutable()
	}
	return p
}

func defaultExecutable() string {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			candidates = append(candidates, filepath.Join(d, "Programs", "Kiro", "bin", "kiro.cmd"))
		}
	case "darwin":
		candidates = append(candidates, "/Applications/Kiro.app/Contents/Resources/app/bin/code")
		if h, err := os.UserHomeDir(); err == nil {
			candidates = append(candidates, filepath.Join(h, "Applications", "Kiro.app", "Contents", "Resources", "app", "bin", "code"))
		}
	default:
		if p, err := exec.LookPath("kiro"); err == nil {
			candidates = append(candidates, p)
		}
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() {
			return c
		}
	}
	return ""
}

// SessionsDir is Kiro's session store.
func (p Paths) SessionsDir() string { return filepath.Join(p.Home, "sessions") }

// Installed: Kiro's agent has run for this user.
func (p Paths) Installed() bool {
	fi, err := os.Stat(p.SessionsDir())
	return err == nil && fi.IsDir()
}

var idPattern = regexp.MustCompile(`^sess_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidID: id looks like a Kiro session id (sess_ and a lowercase uuid).
func ValidID(id string) bool { return idPattern.MatchString(id) }

var (
	ErrBadID    = errors.New("kiro: invalid session id")
	ErrNotFound = errors.New("kiro: no such session")
)
