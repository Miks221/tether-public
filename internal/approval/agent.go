package approval

import (
	"path/filepath"
	"strings"
)

// knownAgent reports whether a process command name looks like a host
// that runs AI agents (Cursor, Codex, Kiro, claude, the Cursor CLI
// `agent`, DSH). "agent" is exact so UserEventAgent and the like are
// not treated as one.
func knownAgent(comm string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(comm)))
	base = strings.TrimSuffix(base, ".exe")
	if base == "agent" {
		return true
	}
	for _, p := range []string{"cursor", "codex", "kiro", "claude", "dsh", "deepseek"} {
		if base == p || strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}
