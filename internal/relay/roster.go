package relay

// The roster file (relay.toml's nodes) lists the nodes allowed to connect,
// one per line: "<node id> <public key, base64> <note>"; blank lines and
// lines starting with # are skipped. It is checked every 2 seconds and
// read again when its modification time or size changed. A file that
// cannot be read, or that has a line that is not a node's, lists no node
// at all (fail closed): every node is cut until it is fixed. A node that
// leaves the roster is cut within the next check: its control connection
// closes with CloseAuth, its sessions with CloseOffline.

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

// maxRosterSize bounds the roster file; a roster lists a few nodes.
const maxRosterSize = 1 << 20

// ParseRoster reads a roster file's content: node id → public key. Every
// line that is not blank or a comment must be a node's: its id is the id of
// its key. The error names the line by number only.
func ParseRoster(data []byte) (map[string]ed25519.PublicKey, error) {
	if len(data) > maxRosterSize {
		return nil, fmt.Errorf("roster: over %d bytes", maxRosterSize)
	}
	nodes := map[string]ed25519.PublicKey{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("roster line %d: want <node id> <public key> <note>", i+1)
		}
		pub, err := identity.DecodePublic(fields[1])
		if err != nil {
			return nil, fmt.Errorf("roster line %d: the public key is not a base64 Ed25519 key", i+1)
		}
		if identity.DeviceID(pub) != fields[0] {
			return nil, fmt.Errorf("roster line %d: the node id is not its public key's", i+1)
		}
		nodes[fields[0]] = pub
	}
	return nodes, nil
}

// RosterLine is a node's line of the roster file: its id, its public key
// and a note on one line (tether relay node-line prints it).
func RosterLine(node string, pub ed25519.PublicKey, note string) string {
	line := node + " " + identity.EncodePublic(pub)
	if note = strings.Join(strings.Fields(note), " "); note != "" {
		line += " " + note
	}
	return line
}

// watchRoster checks the roster file every r.t.roster until ctx ends.
func (r *Relay) watchRoster(ctx context.Context) {
	t := time.NewTicker(r.t.roster)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.checkRoster()
		}
	}
}

// checkRoster reads the roster file when it changed since it was last
// read, and cuts the nodes it no longer lists. An unusable roster is
// logged once until it is usable again.
func (r *Relay) checkRoster() {
	stamp, err := fileStamp(r.cfg.Nodes)
	r.mu.Lock()
	same := err == nil && r.rosterRead && stamp == r.stamp
	r.mu.Unlock()
	if same {
		return
	}
	var nodes map[string]ed25519.PublicKey
	if err == nil {
		nodes, err = readRoster(r.cfg.Nodes)
	}
	r.mu.Lock()
	first, wasUsable := !r.rosterRead, r.roster != nil
	r.rosterRead, r.stamp = true, stamp
	r.roster = nodes // nil when unusable
	cut := r.cutLocked()
	r.mu.Unlock()
	switch {
	case err != nil && (first || wasUsable):
		r.log.Warn("roster unavailable: no node may connect", "path", r.cfg.Nodes, "err", err.Error())
	case err == nil:
		r.log.Info("roster loaded", "path", r.cfg.Nodes, "nodes", len(nodes))
	}
	for _, node := range cut {
		r.log.Info("node cut: not in the roster", "node", node)
	}
}

// cutLocked ends what belongs to nodes the roster does not list: their
// control connections close with CloseAuth, their sessions (waiting,
// spliced or not authenticated yet alike) with CloseOffline. It returns
// the nodes it cut.
func (r *Relay) cutLocked() []string {
	var cut []string
	for node, n := range r.nodes {
		if r.roster[node] != nil {
			continue
		}
		cut = append(cut, node)
		if c := n.ctl; c != nil {
			r.dropControlLocked(c)
			c.stop(CloseAuth, reasonNotListed)
		}
		for s := range n.sessions {
			r.endLocked(s, CloseOffline, reasonOffline)
		}
	}
	return cut
}

// fileStamp is a file's modification time and size, which change when it
// is written.
func fileStamp(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("roster: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("roster: not a regular file")
	}
	return fmt.Sprintf("%d:%d", fi.ModTime().UnixNano(), fi.Size()), nil
}

func readRoster(path string) (map[string]ed25519.PublicKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("roster: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRosterSize+1))
	if err != nil {
		return nil, fmt.Errorf("roster: %w", err)
	}
	return ParseRoster(data)
}
