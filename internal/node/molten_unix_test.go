//go:build unix

package node

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestReadCappedFileRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readCappedFile(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a fifo was read")
		}
	case <-time.After(time.Second):
		t.Fatal("reading a fifo blocked")
	}
}

// Unlink a live Unix socket while the list request is in flight.
func TestMoltenDirectAdmissionRestoresItem(t *testing.T) {
	f, d := moltenReady(t)
	it, _, err := f.n.Queue.Enqueue("mol1", "now please", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		_ = os.Remove(d.Sock())
		return rpctest.Reply{Body: map[string]any{s.List.Sessions: []map[string]any{
			daemonRow("mol1", s.Enums.SessionIdle),
		}}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	_, err = call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("%v", err)
	}
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].ID != it.ID || items[0].Text != "now please" {
		t.Fatalf("queue %+v", items)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a failed admission still sent")
	}
}
