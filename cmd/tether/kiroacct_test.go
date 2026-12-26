package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestKiroAccountRefusesRemote: every account subcommand is local-only and
// rejects --node / --relay / --node-id with exit code 2, before reading any
// input or touching a store.
func TestKiroAccountRefusesRemote(t *testing.T) {
	for _, verb := range []string{"parse", "switch", "status", "undo"} {
		for _, flag := range [][]string{{"--node", "https://host:7420"}, {"--relay", "https://r.example"}, {"--node-id", "dev_000000000000000000000000"}} {
			args := append([]string{verb}, flag...)
			var out, errb bytes.Buffer
			code := cmdKiroAccount(args, strings.NewReader("{}"), &out, &errb)
			if code != 2 {
				t.Fatalf("%s %v: exit %d, want 2", verb, flag, code)
			}
			if !strings.Contains(errb.String(), "not accepted") {
				t.Fatalf("%s %v: stderr = %q", verb, flag, errb.String())
			}
			if out.Len() != 0 {
				t.Fatalf("%s %v: wrote stdout %q", verb, flag, out.String())
			}
		}
	}
}
