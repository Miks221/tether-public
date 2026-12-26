package relay

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestRosterFile(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	good := "# nodes\r\n\n" + RosterLine(a.ID(), a.Public(), "laptop at home") + "\n  " +
		a.ID() + " " + identity.EncodePublic(a.Public()) + "\n" + RosterLine(b.ID(), b.Public(), "") + "\n# end"
	nodes, err := ParseRoster([]byte(good))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(nodes) != 2 || !nodes[a.ID()].Equal(a.Public()) || !nodes[b.ID()].Equal(b.Public()) {
		t.Fatalf("nodes: %v", nodes)
	}
	if line := RosterLine(a.ID(), a.Public(), "laptop"); line != a.ID()+" "+identity.EncodePublic(a.Public())+" laptop" {
		t.Fatalf("roster line: %q", line)
	}
	if nodes, err := ParseRoster(nil); err != nil || len(nodes) != 0 {
		t.Fatalf("an empty roster lists no node: %v %v", nodes, err)
	}
	for name, bad := range map[string]string{
		"id only":         a.ID(),
		"key of another":  a.ID() + " " + identity.EncodePublic(b.Public()) + " x",
		"not a key":       a.ID() + " AAAA x",
		"key not base64":  a.ID() + " %%%% x",
		"id of a key cut": a.ID()[:10] + " " + identity.EncodePublic(a.Public()),
		"one bad line":    RosterLine(b.ID(), b.Public(), "ok") + "\n" + "garbage",
		"too big":         strings.Repeat("#", maxRosterSize+1),
	} {
		if _, err := ParseRoster([]byte(bad)); err == nil {
			t.Fatalf("%s: accepted", name)
		} else if strings.Contains(err.Error(), identity.EncodePublic(a.Public())) {
			t.Fatalf("%s: the error repeats the line: %v", name, err)
		}
	}
}

func TestRemovingANodeFromTheRosterCutsItWithin5s(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{a, b}, nil) // the roster is checked every 2 seconds, as deployed
	na, nb := h.node(a), h.node(b)
	spliced := h.splice(na, "203.0.113.1")
	na.send(map[string]any{"v": 1, "authed": spliced.open.Open})
	fresh := h.splice(na, "203.0.113.2") // not authenticated yet
	waiting := h.client(a.ID(), "", "203.0.113.3")
	na.open()
	other := h.splice(nb, "203.0.113.4")
	roundTrip(t, spliced, "before the cut")
	ends := map[string]chan error{
		"the authed client": drain(spliced.client), "its node leg": drain(spliced.node),
		"the fresh client": drain(fresh.client), "its node leg too": drain(fresh.node),
		"the waiting client": drain(waiting),
	}
	start := time.Now()
	writeRoster(t, h.roster, b)
	if code, _ := na.closed(); code != CloseAuth {
		t.Fatalf("the cut node's control connection: %d", code)
	}
	for what, ended := range ends {
		select {
		case err := <-ended:
			if code, reason := closeOf(err); code != CloseOffline || reason != "node-offline" {
				t.Fatalf("%s closed with %d %q", what, code, reason)
			}
		case <-time.After(5*time.Second - time.Since(start)):
			t.Fatalf("%s is still open 5 seconds after the cut", what)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the cut took %v", d)
	}
	// later clients are told the node is offline; it cannot come back
	refusedWith(t, h.client(a.ID(), "", "203.0.113.5"), CloseOffline, "node-offline")
	if _, err := h.tryNode(a, "198.51.100.9", func(c string) any { return signChallenge(a, testHost, c) }); err == nil {
		t.Fatal("a node cut from the roster connected again")
	}
	// the other node is not touched
	roundTrip(t, other, "after the cut")
	// put back, it connects again
	writeRoster(t, h.roster, a, b)
	eventually(t, "the node is listed again", func() bool {
		n, err := h.tryNode(a, "198.51.100.9", func(c string) any { return signChallenge(a, testHost, c) })
		if err == nil {
			n.ws.CloseNow()
		}
		return err == nil
	})
}

func TestUnreadableRosterFailsClosed(t *testing.T) {
	a := newIdentity(t)
	h := newHarness(t, []*identity.Identity{a}, func(r *Relay) { r.t.roster = 50 * time.Millisecond })
	n := h.node(a)
	p := h.splice(n, "203.0.113.1")
	clientEnded, nodeEnded := drain(p.client), drain(p.node)
	if code, _ := get(t, h.admin+"/healthz"); code != http.StatusOK {
		t.Fatalf("healthz with a roster: %d", code)
	}
	logged := func() int { return strings.Count(h.logs.String(), "roster unavailable") }
	// one line that is not a node's makes the whole file unusable
	writeFile(t, h.roster, RosterLine(a.ID(), a.Public(), "ok")+"\nnot a node line\n")
	if code, _ := n.closed(); code != CloseAuth {
		t.Fatalf("the control connection with an unusable roster: %d", code)
	}
	for _, ended := range []chan error{clientEnded, nodeEnded} {
		if code, _ := closedWith(t, ended); code != CloseOffline {
			t.Fatalf("a leg with an unusable roster: %d", code)
		}
	}
	if _, err := h.tryNode(a, "198.51.100.9", func(c string) any { return signChallenge(a, testHost, c) }); err == nil {
		t.Fatal("a node connected while the roster is unusable")
	}
	refusedWith(t, h.client(a.ID(), "", "203.0.113.1"), CloseOffline, "node-offline")
	if code, _ := get(t, h.admin+"/healthz"); code != http.StatusServiceUnavailable {
		t.Fatalf("healthz with an unusable roster: %d", code)
	}
	time.Sleep(300 * time.Millisecond) // several checks of the same file
	if logged() != 1 {
		t.Fatalf("an unusable roster is logged once, got %d lines:\n%s", logged(), h.logs.String())
	}
	// fixed, it is used again
	writeRoster(t, h.roster, a)
	eventually(t, "the roster is usable again", func() bool { code, _ := get(t, h.admin+"/healthz"); return code == http.StatusOK })
	m := h.node(a)
	roundTrip(t, h.splice(m, "203.0.113.1"), "with the roster fixed")
	// a roster that cannot be read is unusable as well
	if err := os.Remove(h.roster); err != nil {
		t.Fatal(err)
	}
	if code, _ := m.closed(); code != CloseAuth {
		t.Fatalf("the control connection with the roster gone: %d", code)
	}
	if logged() != 2 {
		t.Fatalf("want a second line for the roster gone, got %d", logged())
	}
}
