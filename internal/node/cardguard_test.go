package node

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// The buttons of the 3.23.12 billing and quota cards; "Try again" shows on
// network cards as well and stays a Resume label.
func TestBuiltinNoClickLabels(t *testing.T) {
	var got []string
	for l := range adapters.NoClick(adapters.BuiltinRules(), nil) {
		got = append(got, l)
	}
	sort.Strings(got)
	if want := "Get More Usage|Manage Billing|Set a Monthly Spend Limit|Set up AutoPay|Upgrade|Upgrade to Pro"; strings.Join(got, "|") != want {
		t.Fatalf("never pressed: %v", got)
	}
}

// Spec: billing / quota cards are never pressed — a node.toml rule that
// names one of their buttons as a label to press stops the node.
func TestNodeTomlCannotPressBillingButtons(t *testing.T) {
	cases := map[string]config.CardRule{
		"network accept":     {Class: "network", Text: `(?i)payment`, Accept: []string{"Resume", "Manage Billing"}},
		"approval reject":    {Class: "approval", Accept: []string{"Run"}, Reject: []string{"Get More Usage"}, Both: true},
		"model-terms accept": {Class: "model-terms", Text: `(?i)terms`, Accept: []string{"Upgrade"}},
	}
	for name, rule := range cases {
		cfg := testConfig(t)
		cfg.Cursor.Cards = []config.CardRule{{Class: "quota", Text: `ok`}, rule}
		n, err := New(cfg, Options{})
		if err == nil {
			n.Close()
			t.Fatalf("%s: node started with %+v", name, rule)
		}
		if !strings.Contains(err.Error(), "cursor.cards[1]") || !strings.Contains(err.Error(), "never pressed") {
			t.Fatalf("%s: error must name the entry: %v", name, err)
		}
	}
	// a button named by a node.toml quota rule is just as off limits
	cfg := testConfig(t)
	cfg.Cursor.Cards = []config.CardRule{
		{Class: "model-terms", Text: `(?i)credits`, Accept: []string{"Buy Credits"}},
		{Class: "quota", Text: `(?i)out of credits`, Buttons: []string{"Buy Credits"}},
	}
	if n, err := New(cfg, Options{}); err == nil || !strings.Contains(err.Error(), `cursor.cards[0]: "Buy Credits"`) {
		if n != nil {
			n.Close()
		}
		t.Fatalf("node.toml quota button: %v", err)
	}
	// labels the built-in table presses stay allowed
	cfg = testConfig(t)
	cfg.Cursor.Cards = []config.CardRule{{Class: "network", Text: `(?i)stalled`, Accept: []string{"Try again"}}}
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatalf("Try again is a network label: %v", err)
	}
	n.Close()
}

// Every press goes through clickCard, which refuses billing / quota labels
// before the script is asked anything.
func TestBillingButtonsAreNeverPressed(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	billing := billingCard
	billing.Conversation = "c1"
	fb.show("c1", billing, networkCard)
	waitFor(t, time.Second, func() bool { return len(n.br.list()) == 1 && len(n.br.list()[0].snapshot().Cards) == 2 })
	c := n.br.list()[0]
	for _, label := range []string{"Manage Billing", "Set up AutoPay", "Get More Usage", "Set a Monthly Spend Limit", "Upgrade", "Upgrade to Pro"} {
		if err := n.clickCard(context.Background(), c, billing.ID, label); !errors.Is(err, errNoClick) {
			t.Fatalf("%s: %v", label, err)
		}
	}
	if err := n.clickCard(context.Background(), c, networkCard.ID, "Try again"); err != nil {
		t.Fatalf("Try again: %v", err)
	}
	waitFor(t, time.Second, func() bool { return len(clicks(fb)) > 0 })
	time.Sleep(100 * time.Millisecond)
	for _, op := range fb.opList() {
		if strings.Contains(op, billing.ID) || strings.Contains(op, "Billing") || strings.Contains(op, "Usage") || strings.Contains(op, "Upgrade") {
			t.Fatalf("a billing / quota button reached the script: %s", op)
		}
	}
	if !strings.Contains(logs.String(), "billing / quota button") || strings.Contains(logs.String(), "Payment failed") {
		t.Fatalf("log: %s", logs.String())
	}
}
