package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// An inheriting device paired over the relay, with no account-grants.json,
// holds the missing file's "*" and still cannot interrupt or answer. The
// daemon sees neither request.
func TestByNameOnlyAccountFileMissing(t *testing.T) {
	n, _, rel, _ := startRelayNode(t)
	if _, err := os.Stat(filepath.Join(n.cfg.Paths.Config, capability.AccountFile)); !os.IsNotExist(err) {
		t.Fatalf("account grants file: %v", err)
	}
	n.cfg.Cursor.Version = moltenTestVersion
	home := shortHome(t)
	n.setMoltenHome(home)
	f := moltenFixtureOf(t, n, home, t.TempDir())
	d := f.daemon()
	link := issueRelayLink(t, n)
	awaitPairingWindow(t, rel, n)
	dev, err := pairOverRelay(t, rel, link, "198.51.100.11", relayPairing{name: "phone", storage: capability.KeyNonExportable})
	if err != nil {
		t.Fatal(err)
	}
	got := n.rem.roster.Get(dev.ID())
	if got == nil || !got.Inherit || got.Has(capability.CursorInterrupt) || got.Has(capability.CursorInteractionRespond) {
		t.Fatalf("roster %+v", got)
	}
	cl, _ := dialRelay(t, rel, n, dev, "198.51.100.11")
	for _, action := range []string{string(capability.CursorInterrupt), string(capability.CursorInteractionRespond)} {
		res := cl.do(signed(n, dev, action, `{"id":"mol1","turn":"t1"}`))
		if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized {
			t.Fatalf("%s: %+v", action, res)
		}
	}
	if n := len(d.CallsTo(rpc.SendMessage())) + len(d.CallsTo(rpc.InterruptTurn())) +
		len(d.CallsTo(rpc.RespondToInteraction())) + len(d.CallsTo(rpc.CancelQueuedTurn())); n != 0 {
		t.Fatalf("the daemon received %d writes", n)
	}
}
