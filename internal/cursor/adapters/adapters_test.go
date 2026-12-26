package adapters

import (
	"regexp"
	"strings"
	"testing"
)

func TestRuleCheck(t *testing.T) {
	text := regexp.MustCompile(`(?i)terms`)
	ok := []Rule{
		{Class: ClassModelTerms, Text: text, Buttons: []string{"Accept"}, Accept: []string{"Accept"}, Reject: []string{"Decline"}},
		{Class: ClassApproval, Accept: []string{"Run"}, Reject: []string{"Skip"}, Both: true},
		{Class: ClassBilling, Buttons: []string{"Manage Billing"}},
		{Class: ClassUnknown, Text: text},
		{Class: ClassNetwork, Text: text, Accept: []string{"重试"}},
	}
	for i, r := range ok {
		if err := r.Check(); err != nil {
			t.Fatalf("rule %d: %v", i, err)
		}
	}
	bad := map[string]Rule{
		"unknown class":      {Class: "outage", Text: text},
		"claims every card":  {Class: ClassNetwork, Accept: []string{"Resume"}},
		"both without pair":  {Class: ClassApproval, Accept: []string{"Run"}, Both: true},
		"billing clicks":     {Class: ClassBilling, Text: text, Accept: []string{"Manage Billing"}},
		"quota clicks":       {Class: ClassQuota, Text: text, Reject: []string{"Dismiss"}},
		"unknown clicks":     {Class: ClassUnknown, Text: text, Accept: []string{"OK"}},
		"empty label":        {Class: ClassNetwork, Text: text, Buttons: []string{""}},
		"padded label":       {Class: ClassNetwork, Text: text, Accept: []string{" Resume"}},
		"control in label":   {Class: ClassNetwork, Text: text, Accept: []string{"Re\nsume"}},
		"label too long":     {Class: ClassNetwork, Text: text, Buttons: []string{strings.Repeat("x", maxLabel+1)}},
		"approval, no limit": {Class: ClassApproval, Reject: []string{"Deny"}},
	}
	for name, r := range bad {
		if err := r.Check(); err == nil {
			t.Fatalf("%s: accepted %+v", name, r)
		}
	}
}

func TestClassifyTakesTheFirstMatch(t *testing.T) {
	rules := []Rule{
		{Class: ClassQuota, Text: regexp.MustCompile(`limit`), Buttons: []string{"Try again"}},
		{Class: ClassNetwork, Buttons: []string{"Try again"}, Accept: []string{"Try again"}},
	}
	if r, ok := Classify(rules, "rate limit", []string{"Try again"}); !ok || r.Class != ClassQuota {
		t.Fatalf("got %+v", r)
	}
	if r, ok := Classify(rules, "stalled", []string{"Try again"}); !ok || r.Class != ClassNetwork || r.AcceptLabel([]string{"Try again"}) != "Try again" {
		t.Fatalf("got %+v", r)
	}
	if r, ok := Classify(rules, "stalled", []string{"Close"}); ok || r.Class != ClassUnknown {
		t.Fatalf("got %+v", r)
	}
	if got := strings.Join(Labels(rules, "Accept", "Try again"), "|"); got != "Accept|Try again" {
		t.Fatalf("labels %s", got)
	}
}
