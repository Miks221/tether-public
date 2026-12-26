//go:build darwin || linux

package approval

import "os"

// AgentHost reports whether this process's ancestry includes a known
// agent host. Best effort: a missing ps or /proc is false.
func AgentHost() bool {
	pid := os.Getppid()
	seen := map[int]struct{}{}
	for pid > 1 {
		if _, ok := seen[pid]; ok {
			break
		}
		seen[pid] = struct{}{}
		name, ppid, ok := procOf(pid)
		if !ok {
			break
		}
		if knownAgent(name) {
			return true
		}
		pid = ppid
	}
	return false
}
