package v3_32_24

import (
	"regexp"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// Rules is the 3.32.24 card table, built from the UI strings of the bundle
// (the same as 3.23.12's).
// Order matters: quota before network ("Try again" shows on both), approval
// last. Billing and quota cards are only reported, so they name no labels to
// click. Stopped takes what the earlier rules leave of the cards with
// Cursor's own Resume or Try again: the provider, capacity and generic error
// cards, whose words come from the server, and "Error resuming chat". A
// model agreement prompt has no sample yet (its text comes from Cursor's
// server) and stays unknown unless node.toml adds a rule.
func Rules() []adapters.Rule {
	return []adapters.Rule{
		{
			Class:   adapters.ClassBilling,
			Text:    regexp.MustCompile(`(?i)unpaid invoice|pay your invoice|payment failed|update your payment method|billing|autopay|card (was )?declined`),
			Buttons: []string{"Manage Billing", "Set up AutoPay"},
		},
		{
			Class:   adapters.ClassQuota,
			Text:    regexp.MustCompile(`(?i)rate limit|usage limit|limit reached|hit your .{0,40}limit|spend limit|out of (fast )?requests|get more usage`),
			Buttons: []string{"Get More Usage", "Set a Monthly Spend Limit", "Upgrade", "Upgrade to Pro", "Try again"},
		},
		{
			Class:   adapters.ClassNetwork,
			Text:    regexp.MustCompile(`(?i)connection failed|connection stalled|check your network|network (error|connection)|failed to connect|connection (error|lost|was interrupted|closed)|timed out|econnreset|etimedout|socket hang up`),
			Buttons: []string{"Resume", "Try again", "Reload Window"},
			Accept:  []string{"Resume", "Try again"},
		},
		{
			Class:   adapters.ClassStopped,
			Buttons: []string{"Resume", "Try again"},
			Accept:  []string{"Resume", "Try again"},
		},
		{
			Class:  adapters.ClassApproval,
			Accept: []string{"Run", "Allow", "Approve", "Continue", "Switch", "Authenticate", "Connect GitHub"},
			Reject: []string{"Stop", "Skip", "Deny", "Reject", "Cancel"},
			Both:   true,
		},
	}
}

// genericLabels are scanned so that prompts without a rule (such as a model
// agreement) still reach the client as unknown cards.
var genericLabels = []string{"Accept", "Agree", "I Agree", "Accept and Continue", "Use This Model", "Continue", "Dismiss", "Got it"}

// CardLabels are the button labels the bridge script looks for when it scans
// the UI for error cards, dialogs and approval requests.
func CardLabels() []string { return adapters.Labels(Rules(), genericLabels...) }

// TurnEnd reads the data-composer-status a 3.32.24 composer shows.
// generating: its turn runs. cancelled: Stop was pressed; seen in the
// composer bar of a logged-in folder window in the same report that shows
// generating end (one sample), and in the logged-out isolated copy. A
// composer that has never sent anything shows cancelled while idle as well,
// so a status only decides a turn the node has seen running. completed: a
// normal end, seen in the same kind of window in the report that ends the
// turn. completed and aborted are statuses Cursor stores for composers in
// state.vscdb and has in its UI status set; aborted has not been seen on
// screen. Windows without a folder (.ui-prompt-input) have no samples.
func TurnEnd(status string) string {
	switch status {
	case "generating":
		return adapters.TurnRunning
	case "cancelled", "aborted":
		return adapters.TurnStopped
	case "completed":
		return adapters.TurnCompleted
	}
	return ""
}
