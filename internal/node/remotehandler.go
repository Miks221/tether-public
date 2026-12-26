package node

import "net/http"

// RemoteHandler is the tailnet entry (POST /pair, GET /ws, the PWA) exactly
// as Start serves it on listen.tailnet. It lets tests of other packages (the
// CLI's remote mode) serve the entry on a loopback test listener, which
// listen.tailnet itself never admits.
func (n *Node) RemoteHandler() http.Handler { return n.rem }
