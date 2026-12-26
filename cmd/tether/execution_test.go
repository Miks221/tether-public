package main

import (
	"strings"
	"testing"
)

func TestCLIExecution(t *testing.T) {
	_, _, cfg := startCLINode(t)
	for _, args := range [][]string{{"codex", "network"}, {"status"}} {
		code, out, errOut := tether(t, "", append([]string{"execution", "--config", cfg}, args...)...)
		if code != 0 || !strings.Contains(out, "codex: network") {
			t.Fatalf("%d %s %s", code, out, errOut)
		}
	}
	for _, args := range [][]string{{"codex", "full"}, {"--node", "https://example.invalid", "codex", "network"}, {"codex", "invalid"}} {
		if code, _, _ := tether(t, "", append([]string{"execution", "--config", cfg}, args...)...); code == 0 {
			t.Fatalf("allowed %v", args)
		}
	}
	for _, host := range []string{"cursor", "codex", "dsh", "antigravity"} {
		mode := "full"
		if host == "antigravity" {
			mode = "eager"
		}
		code, out, errOut := tether(t, "", "execution", "--config", cfg, host, mode, "--confirm")
		if code != 0 || !strings.Contains(out, host+": "+mode) {
			t.Fatal(host, code, out, errOut)
		}
	}
}
