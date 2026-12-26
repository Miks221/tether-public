package node

import "github.com/Miks221/tether-public/internal/loginsync"

// startLoginSync does not create a worker or read stores unless opted in.
func (n *Node) startLoginSync() {
	if !n.cfg.LoginSync.Enabled() {
		return
	}
	m := loginsync.New(n.cfg, n.log)
	m.Paused = n.historyHeld
	n.bg.Add(1)
	go func() { defer n.bg.Done(); m.Run(n.ctx) }()
}
