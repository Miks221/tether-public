//go:build !windows

package node

import "testing"

// Off Windows the node never reports itself elevated.
func TestNotElevatedOffWindows(t *testing.T) {
	if processElevated() {
		t.Fatal("processElevated must be false off Windows")
	}
}
