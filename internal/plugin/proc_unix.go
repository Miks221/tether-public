//go:build !windows

package plugin

import (
	"os/exec"
	"sync"
	"syscall"
)

// procGroup is the process group of the plugin and everything it starts.
type procGroup struct {
	mu   sync.Mutex
	cmd  *exec.Cmd
	done bool
}

func newProcGroup(cmd *exec.Cmd) *procGroup {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &procGroup{cmd: cmd}
}

func (g *procGroup) attach(*exec.Cmd) error { return nil }

func (g *procGroup) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd.Process != nil && !g.done {
		_ = syscall.Kill(-g.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (g *procGroup) release() {
	g.kill()
	g.mu.Lock()
	g.done = true
	g.mu.Unlock()
}
