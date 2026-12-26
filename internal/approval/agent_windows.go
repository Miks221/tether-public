//go:build windows

package approval

// AgentHost is not implemented on Windows (phase 1).
func AgentHost() bool { return false }
