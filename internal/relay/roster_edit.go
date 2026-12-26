package relay

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/identity"
)

// rosterEditGate, when set, runs after the new lines are checked and
// before the file is replaced. Tests use it so two editors overlap.
var rosterEditGate func()

// EditRoster reads the roster file, lets fn change its lines (comments and
// blank lines included), checks the result with ParseRoster, and replaces
// the file by renaming a temporary file in the same directory. The relay
// re-reads this file every couple of seconds and lists no node at all when
// the file is unreadable or a line is not a node's, so a half-written file
// would cut every computer. On Unix the read, change and rename hold an
// exclusive lock on a sibling lock file. The new file keeps the original
// mode. As root it also keeps the original owner. Otherwise it keeps the
// group, and refuses to publish a file whose owner or group would differ,
// which would leave the relay user unable to read the roster. fn's error,
// a result ParseRoster refuses, or an owner that cannot be kept leaves the
// file untouched.
func EditRoster(path string, fn func(lines []string) ([]string, error)) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("roster: %s is not a regular file", path)
	}
	unlock, err := lockRoster(path, fi)
	if err != nil {
		return err
	}
	defer unlock()
	fi, err = os.Lstat(path)
	if err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("roster: %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRosterSize+1))
	f.Close()
	if err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if len(data) > maxRosterSize {
		return fmt.Errorf("roster: over %d bytes", maxRosterSize)
	}
	lines := splitRoster(data)
	out, err := fn(lines)
	if err != nil {
		return err
	}
	body := joinRoster(out)
	if _, err := ParseRoster(body); err != nil {
		return err
	}
	if rosterEditGate != nil {
		rosterEditGate()
	}
	return replaceRoster(path, fi, body)
}

// Allow adds line to the roster file, or replaces the line that already
// names the same node. line is "<node id> <public key> <note>"; the note
// may contain spaces. The node id must be the id of that key. The file is
// left untouched unless the result lists that node on exactly one line.
func Allow(path, line string) error {
	id, err := validRosterLine(line)
	if err != nil {
		return err
	}
	return EditRoster(path, func(lines []string) ([]string, error) {
		out, err := allowLines(lines, line)
		if err != nil {
			return nil, err
		}
		if err := rosterResult(out, id, 1); err != nil {
			return nil, err
		}
		return out, nil
	})
}

// Deny removes every roster line of the node id. An id that is not listed
// is an error and the file is left as it was. The file is left untouched
// if that id would still be listed.
func Deny(path, nodeID string) error {
	return EditRoster(path, func(lines []string) ([]string, error) {
		out, err := denyLines(lines, nodeID)
		if err != nil {
			return nil, err
		}
		if err := rosterResult(out, strings.TrimSpace(nodeID), 0); err != nil {
			return nil, err
		}
		return out, nil
	})
}

func allowLines(lines []string, line string) ([]string, error) {
	id, err := validRosterLine(line)
	if err != nil {
		return nil, err
	}
	line = strings.TrimSpace(line)
	var out []string
	replaced := false
	for _, existing := range lines {
		if nid, ok := rosterNodeID(existing); ok && nid == id {
			if !replaced {
				out = append(out, line)
				replaced = true
			}
			continue
		}
		out = append(out, existing)
	}
	if !replaced {
		out = append(out, line)
	}
	return out, nil
}

func denyLines(lines []string, nodeID string) ([]string, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" || len(nodeID) > 128 || strings.ContainsAny(nodeID, " \t\r\n") {
		return nil, errors.New("roster: deny takes one node id")
	}
	var out []string
	found := false
	for _, existing := range lines {
		if nid, ok := rosterNodeID(existing); ok && nid == nodeID {
			found = true
			continue
		}
		out = append(out, existing)
	}
	if !found {
		return nil, fmt.Errorf("roster: %s is not in the roster", nodeID)
	}
	return out, nil
}

// rosterResult checks the edited lines with ParseRoster. want is how many
// lines of id may remain: one after allow, none after deny.
func rosterResult(lines []string, id string, want int) error {
	nodes, err := ParseRoster(joinRoster(lines))
	if err != nil {
		return err
	}
	got := 0
	for _, line := range lines {
		if nid, ok := rosterNodeID(line); ok && nid == id {
			got++
		}
	}
	listed := nodes[id] != nil
	if got != want || listed != (want > 0) {
		return fmt.Errorf("roster: %s was not updated", id)
	}
	return nil
}

// validRosterLine checks line the way ParseRoster checks one node line,
// and returns its node id. The error does not repeat the line.
func validRosterLine(line string) (string, error) {
	if strings.ContainsAny(line, "\r\n") || len(line) > 2048 {
		return "", errors.New("roster: a roster line is one line")
	}
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", errors.New("roster: want <node id> <public key> <note>")
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", errors.New("roster: want <node id> <public key> <note>")
	}
	pub, err := identity.DecodePublic(fields[1])
	if err != nil {
		return "", errors.New("roster: the public key is not a base64 Ed25519 key")
	}
	if identity.DeviceID(pub) != fields[0] {
		return "", errors.New("roster: the node id is not its public key's")
	}
	return fields[0], nil
}

// rosterNodeID is the node id of a roster line. Comments and blank lines
// are not lines of a node. The id is the first field, as in ParseRoster,
// so a tab-separated line names the same node as a space-separated one.
func rosterNodeID(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false
	}
	fields := strings.Fields(line)
	if len(fields) == 0 || fields[0] == "" {
		return "", false
	}
	return fields[0], true
}

func splitRoster(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return []string{}
	}
	return strings.Split(text, "\n")
}

func joinRoster(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// replaceRoster publishes body as path. The temporary file is in the same
// directory, so the rename is atomic on the filesystem the relay is reading.
func replaceRoster(path string, fi os.FileInfo, body []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".roster-*")
	if err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(name)
		}
	}()
	if _, err := tmp.Write(body); err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if uid, gid, ok := fileOwner(fi); ok {
		// Not root: the uid cannot be changed. Setting the group and then
		// requiring both ids to match leaves the original file in place
		// when the relay user would lose read access.
		var err error
		if euid() == 0 {
			err = chownFile(name, uid, gid)
		} else {
			err = chownFile(name, -1, gid)
		}
		if err != nil {
			return fmt.Errorf("roster: %w", err)
		}
		st, err := os.Stat(name)
		if err != nil {
			return fmt.Errorf("roster: %w", err)
		}
		gotUID, gotGID, gotOK := fileOwner(st)
		if !gotOK || gotUID != uid || gotGID != gid {
			return errors.New("roster: the file owner would change; run it again with sudo")
		}
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("roster: %w", err)
	}
	done = true
	return nil
}
