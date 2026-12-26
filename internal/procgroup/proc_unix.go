//go:build !windows

package procgroup

import (
	"os/exec"
	"sync"
	"syscall"
)

// Group is the process group of the app-server and everything it
// starts, so ending it ends sandboxed commands and MCP servers too.
type Group struct {
	mu   sync.Mutex
	cmd  *exec.Cmd
	done bool
}

func New(cmd *exec.Cmd) *Group {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &Group{cmd: cmd}
}

func (g *Group) Attach(*exec.Cmd) error { return nil }

// kill ends the app-server and everything it started.
func (g *Group) Kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd.Process != nil && !g.done {
		_ = syscall.Kill(-g.cmd.Process.Pid, syscall.SIGKILL)
	}
}

// release ends what is left of the group once the app-server has exited;
// the group id cannot be reused while a member is alive.
func (g *Group) Release() {
	g.Kill()
	g.mu.Lock()
	g.done = true
	g.mu.Unlock()
}
