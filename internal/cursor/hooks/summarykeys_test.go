package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// A window's script passes on of a tool call in progress only the arguments
// ToolSummary reads, so the node sums it up as the history's tool rows: the
// list in every adapter's script that has one is summaryKeys, in its order.
func TestBridgeScriptsPassOnTheSummaryKeys(t *testing.T) {
	scripts, err := filepath.Glob(filepath.Join("..", "adapters", "*", "bridge.js"))
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`(?m)^const SUMMARY_KEYS = (\[[^\]]*\]);$`)
	found := 0
	for _, path := range scripts {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := list.FindSubmatch(src)
		if m == nil {
			continue
		}
		found++
		var keys []string
		if err := json.Unmarshal(m[1], &keys); err != nil {
			t.Fatalf("%s: SUMMARY_KEYS: %v", path, err)
		}
		if !slices.Equal(keys, summaryKeys) {
			t.Errorf("%s: SUMMARY_KEYS %q, summaryKeys %q", path, keys, summaryKeys)
		}
	}
	if found == 0 {
		t.Fatal("no adapter's bridge script has a SUMMARY_KEYS list")
	}
}
