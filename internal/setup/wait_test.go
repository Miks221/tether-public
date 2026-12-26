package setup

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRelayWaitGivesUpOnAnotherRelay(t *testing.T) {
	old := otherRelayGrace
	otherRelayGrace = 30 * time.Millisecond
	t.Cleanup(func() { otherRelayGrace = old })
	w := RelayWait{
		Every:   5 * time.Millisecond,
		WantURL: "wss://a.example",
		Status:  func() (RelayState, error) { return RelayState{Connected: true, URL: "wss://b.example"}, nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := w.Until(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "wss://b.example") {
		t.Fatalf("want an error naming the other relay, got %v", err)
	}
}

func TestRelayStateMatchesURL(t *testing.T) {
	if !(RelayState{Connected: true}).Matches("wss://a.example") {
		t.Fatal("a node that does not report a url should still count as connected")
	}
	if (RelayState{Connected: true, URL: "wss://b.example"}).Matches("wss://a.example") {
		t.Fatal("a different url counted as the chosen relay")
	}
	if !(RelayState{Connected: true, URL: "wss://a.example"}).Matches("wss://a.example") {
		t.Fatal("the same url did not match")
	}
	if (RelayState{URL: "wss://a.example"}).Matches("wss://a.example") {
		t.Fatal("a disconnected node matched")
	}
}
