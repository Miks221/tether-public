package kiro

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseConfigOptions(t *testing.T) {
	raw := `{"modes":{},"configOptions":[
		{"id":"mode","name":"Mode","category":"mode","type":"select","currentValue":"agent",
			"options":[{"value":"agent","name":"Agent"},{"value":"plan","name":"Plan"}]},
		{"id":"model","name":"Model","category":"model","type":"select","currentValue":"claude-sonnet-4.5","options":[
			{"group":"anthropic","name":"Anthropic","options":[
				{"value":"claude-sonnet-4.5","name":"Claude Sonnet 4.5\n  (fast)","description":"x"},
				{"value":"claude-opus-4.1","name":""}]},
			{"value":"auto","name":"Auto"},
			{"value":"auto","name":"listed twice"},
			{"value":"has space","name":"refused"},
			{"value":"` + strings.Repeat("m", 129) + `","name":"too long"},
			{"value":7,"name":"not a string"}]},
		{"id":"thinking","type":"boolean","currentValue":true},
		{"id":"bad id!","type":"select","currentValue":"x","options":[]},
		"not an option"]}`
	got := parseConfigOptions(json.RawMessage(raw))
	want := []ConfigOption{
		{ID: "mode", Category: "mode", Current: "agent", Values: []ConfigValue{{"agent", "Agent"}, {"plan", "Plan"}}},
		{ID: "model", Category: "model", Current: "claude-sonnet-4.5", Values: []ConfigValue{
			{"claude-sonnet-4.5", "Claude Sonnet 4.5 (fast)"}, {"claude-opus-4.1", "claude-opus-4.1"}, {"auto", "Auto"}}},
		{ID: "thinking", Values: []ConfigValue{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if o, ok := ModelOption(got); !ok || o.ID != "model" {
		t.Fatalf("model option %+v %v", o, ok)
	}
	if o, ok := ModelOption([]ConfigOption{{ID: "mode"}, {ID: "llm", Category: "model"}}); !ok || o.ID != "llm" {
		t.Fatalf("by category %+v %v", o, ok)
	}
	if _, ok := ModelOption(got[:1]); ok {
		t.Fatal("a model option found among modes")
	}
	for _, bad := range []string{``, `null`, `[]`, `{}`, `{"configOptions":{}}`} {
		if opts := parseConfigOptions(json.RawMessage(bad)); len(opts) != 0 {
			t.Fatalf("%q: %+v", bad, opts)
		}
	}

	var many []string
	for i := range maxConfigValues + 50 {
		many = append(many, fmt.Sprintf(`{"value":"m-%d","name":"M"}`, i))
	}
	opts := parseConfigOptions(json.RawMessage(`{"configOptions":[{"id":"model","options":[` + strings.Join(many, ",") + `]}]}`))
	if len(opts) != 1 || len(opts[0].Values) != maxConfigValues || opts[0].Values[maxConfigValues-1].Value != fmt.Sprintf("m-%d", maxConfigValues-1) {
		t.Fatalf("%d options, %d values", len(opts), len(opts[0].Values))
	}
}
