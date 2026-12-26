package v3_23_12

import (
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// Samples are the UI strings found in the 3.23.12 bundle (evidence
// 7.2-7.3-ui-surface-static); none come from a real conversation.
func TestClassifySamples(t *testing.T) {
	cases := []struct {
		text    string
		buttons []string
		class   string
		accept  string
		reject  string
	}{
		{"Connection failed The connection failed 3 times. Please check your network connection and try again.", []string{"Resume", "Reload Window"}, "network", "Resume", ""},
		{"Connection failed The connection stalled. Please try again.", []string{"Try again"}, "network", "Try again", ""},
		{"You've hit your rate limit on your current plan", []string{"Get More Usage"}, "quota", "", ""},
		{"Usage limit reached, but you can continue at reduced speeds.", []string{"Set a Monthly Spend Limit"}, "quota", "", ""},
		{"You've hit your rate limit on your current plan Try again later", []string{"Try again"}, "quota", "", ""},
		{"Payment failed Please update your payment method to keep using Cursor.", []string{"Manage Billing"}, "billing", "", ""},
		{"You have an unpaid invoice. Pay your invoice to keep using this model.", []string{"Manage Billing"}, "billing", "", ""},
		{"Waiting for approval npm install left-pad", []string{"Run", "Stop"}, "approval", "Run", "Stop"},
		{"go test ./...", []string{"Run", "Skip"}, "approval", "Run", "Skip"},
		{"Waiting for approval to use linear", []string{"Allow", "Deny"}, "approval", "Allow", "Deny"},
		{"Waiting for approval Search the web for golang release notes", []string{"Continue", "Cancel"}, "approval", "Continue", "Cancel"},
		{"Switch to Plan mode?", []string{"Switch", "Skip"}, "approval", "Switch", "Skip"},
		{"Something we have never seen", []string{"Dismiss"}, "unknown", "", ""},
		// what the earlier rules leave of Cursor's own Resume / Try again
		{"Error An unexpected error occurred.", []string{"Try again"}, "stopped", "Try again", ""},
		{"Synthetic provider wording: the model is overloaded", []string{"Resume"}, "stopped", "Resume", ""},
		{"Error resuming chat A background task finished, but the chat couldn't resume. Try again in a moment.", []string{"Resume"}, "stopped", "Resume", ""},
		{"Error An unexpected error occurred.", []string{"Resume", "Reload Window"}, "stopped", "Resume", ""},
	}
	rules := Rules()
	for _, c := range cases {
		r, _ := adapters.Classify(rules, c.text, c.buttons)
		if r.Class != c.class {
			t.Fatalf("%q %v: class %q, want %q", c.text, c.buttons, r.Class, c.class)
		}
		if got := r.AcceptLabel(c.buttons); got != c.accept {
			t.Fatalf("%q: accept %q, want %q", c.text, got, c.accept)
		}
		if got := r.RejectLabel(c.buttons); got != c.reject {
			t.Fatalf("%q: reject %q, want %q", c.text, got, c.reject)
		}
	}
}

func TestBillingAndQuotaAreNeverClicked(t *testing.T) {
	for _, r := range Rules() {
		if (r.Class == "billing" || r.Class == "quota") && (len(r.Accept) > 0 || len(r.Reject) > 0) {
			t.Fatalf("%s rule names clickable labels: %+v", r.Class, r)
		}
	}
}

func TestModelTermsHasNoBuiltInRuleYet(t *testing.T) {
	for _, r := range Rules() {
		if r.Class == "model-terms" {
			t.Fatal("no sample of the model agreement prompt exists yet; it must stay unknown until one is recorded")
		}
	}
	r, _ := adapters.Classify(Rules(), "By continuing you accept the model's terms", []string{"Accept"})
	if r.Class != "unknown" {
		t.Fatalf("got %q", r.Class)
	}
}

func TestEditReviewButtonsAreNotApprovals(t *testing.T) {
	r, _ := adapters.Classify(Rules(), "main.go +12 -3", []string{"Keep", "Undo"})
	if r.Class == "approval" || r.Class == "stopped" {
		t.Fatal("Keep / Undo on an edit does not block the agent and must not reach the phone as an approval")
	}
}

// The error kinds are the bundle's enum: a number names its kind, and the
// plan and account limits are the ones left to a person.
func TestErrorKindsNameTheBundlesEnum(t *testing.T) {
	for kind, want := range map[int]struct {
		name  string
		quota bool
	}{
		41: {"RESOURCE_EXHAUSTED", false}, 57: {"PROVIDER_ERROR", false}, 59: {"INTERNAL", false}, 56: {"NETWORK_ERROR", false},
		50: {"RATE_LIMITED", true}, 51: {"RATE_LIMITED_CHANGEABLE", true}, 44: {"USAGE_PRICING_REQUIRED", true}, 65: {"ACCOUNT_CLOSED", true},
		67: {"FREE_TIER_UPGRADE_REQUIRED", true},
		14: {"OPENAI_RATE_LIMIT_EXCEEDED", false}, 99: {"", false}, -1: {"", false},
	} {
		if name, quota := ErrorKind(kind); name != want.name || quota != want.quota {
			t.Fatalf("kind %d: %q %v, want %q %v", kind, name, quota, want.name, want.quota)
		}
	}
	if len(errorKinds) != 60 {
		t.Fatalf("%d kinds; the 3.23.12 enum has 59, and 3.32 adds 67", len(errorKinds))
	}
	if a, ok := adapters.For(Version); !ok || a.ErrorKind == nil {
		t.Fatal("the registered adapter must name error kinds")
	}
}

func TestBuiltInRulesPassTheRuleCheck(t *testing.T) {
	for i, r := range Rules() {
		if err := r.Check(); err != nil {
			t.Fatalf("rule %d (%s): %v", i, r.Class, err)
		}
	}
	a, ok := adapters.For(Version)
	if !ok || a.Rules == nil || a.CardLabels == nil || len(a.Rules()) != len(Rules()) {
		t.Fatal("the registered adapter must carry the card table and its labels")
	}
}

func TestTurnEndReadsTheComposerStatus(t *testing.T) {
	for status, want := range map[string]string{
		"cancelled": adapters.TurnStopped, "aborted": adapters.TurnStopped, "completed": adapters.TurnCompleted,
		"generating": adapters.TurnRunning, "": "", "none": "", "error": "",
	} {
		if got := TurnEnd(status); got != want {
			t.Fatalf("%q: %q, want %q", status, got, want)
		}
	}
	if a, ok := adapters.For(Version); !ok || a.TurnEnd == nil {
		t.Fatal("the registered adapter must read how a turn ended")
	}
}

func TestCardLabelsCoverTheTable(t *testing.T) {
	labels := strings.Join(CardLabels(), "|")
	for _, want := range []string{"Resume", "Try again", "Run", "Stop", "Allow", "Deny", "Manage Billing", "Get More Usage", "Accept", "Agree"} {
		if !strings.Contains("|"+labels+"|", "|"+want+"|") {
			t.Fatalf("label %q missing from %s", want, labels)
		}
	}
	for _, never := range []string{"Keep", "Undo", "OK", "Close"} {
		if strings.Contains("|"+labels+"|", "|"+never+"|") {
			t.Fatalf("label %q would make every edit or dialog a card", never)
		}
	}
}
