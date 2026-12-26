package adapters

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestNoClick(t *testing.T) {
	text := regexp.MustCompile(`x`)
	builtin := []Rule{
		{Class: ClassBilling, Text: text, Buttons: []string{"Manage Billing"}},
		{Class: ClassQuota, Text: text, Buttons: []string{"Get More Usage", "Try again"}},
		{Class: ClassNetwork, Text: text, Buttons: []string{"Reload Window"}, Accept: []string{"Resume", "Try again"}},
		{Class: ClassApproval, Accept: []string{"Run"}, Reject: []string{"Skip"}, Both: true},
	}
	custom := []Rule{
		{Class: ClassQuota, Text: text, Buttons: []string{"Buy Credits", "Run"}},
		// a node.toml rule cannot make a billing / quota label pressable
		{Class: ClassApproval, Accept: []string{"Get More Usage"}, Reject: []string{"Skip"}, Both: true},
	}
	var got []string
	for l := range NoClick(builtin, custom) {
		got = append(got, l)
	}
	sort.Strings(got)
	if want := "Buy Credits|Get More Usage|Manage Billing"; strings.Join(got, "|") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
	if len(NoClick(nil, nil)) != 0 {
		t.Fatal("no rules, nothing forbidden")
	}
}
