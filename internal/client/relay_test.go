package client

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// fakeRelayNode serves a node's side of the end-to-end handshake on every
// WebSocket, then answers the device's hello with one that names helloID,
// and reports on frames whatever the device sent after its hello.
func fakeRelayNode(t *testing.T, node *identity.Identity, dev *identity.Identity, helloID string) (base string, frames <-chan string) {
	t.Helper()
	after := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		s, err := e2e.Accept(ctx, e2eConn{ws}, e2e.Node{Identity: node, Name: "desk", Mode: e2e.ModeSession, Device: func(id string) ed25519.PublicKey {
			if id == dev.ID() {
				return dev.Public()
			}
			return nil
		}})
		if err != nil {
			after <- "handshake: " + err.Error()
			return
		}
		if _, err := s.Read(ctx); err != nil {
			after <- "no hello: " + err.Error()
			return
		}
		hello, _ := json.Marshal(protocol.NewNodeHello(helloID, "fake"))
		if err := s.Write(ctx, hello); err != nil {
			return
		}
		if msg, err := s.Read(ctx); err == nil {
			after <- string(msg)
		} else {
			after <- ""
		}
	}))
	t.Cleanup(srv.Close)
	return "ws://" + srv.Listener.Addr().String(), after
}

// Through a relay the node's hello must name the node whose key the
// handshake pinned: one naming another node gets nothing sent to it.
func TestDialRelayRefusesAHelloForAnotherNode(t *testing.T) {
	node, _ := identity.Generate()
	other, _ := identity.Generate()
	dev, _ := identity.Generate()
	for _, tc := range []struct {
		hello string
		ok    bool
	}{{node.ID(), true}, {other.ID(), false}} {
		base, frames := fakeRelayNode(t, node, dev, tc.hello)
		opts := Options{Identity: dev, DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second, RelayBase: func(string) string { return base }}
		s, err := DialRelay(RelayNode{Relay: "relay.example.com", ID: node.ID(), Key: node.Public(), Name: "desk"}, opts)
		if tc.ok {
			if err != nil {
				t.Fatalf("a hello naming the pinned node: %v", err)
			}
			s.Close()
			<-frames
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "names itself "+other.ID()) {
			t.Fatalf("a hello naming another node: %v", err)
		}
		select {
		case got := <-frames:
			if got != "" {
				t.Fatalf("the device sent %q after a hello naming another node", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the session stayed open after a hello naming another node")
		}
	}
}
