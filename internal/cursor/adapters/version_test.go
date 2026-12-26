package adapters

import (
	"strings"
	"testing"
)

func TestCompareCursorVersion(t *testing.T) {
	less := func(a, b string) {
		t.Helper()
		if compareCursorVersion(a, b) >= 0 {
			t.Fatalf("%s should be before %s", a, b)
		}
	}
	equal := func(a, b string) {
		t.Helper()
		if compareCursorVersion(a, b) != 0 {
			t.Fatalf("%s should equal %s", a, b)
		}
	}
	less("3.4.0", "3.32.25")
	less("3.32.25-rc", "3.32.25")
	less("3.32.25", "10.0.0")
	less("3.32.25-alpha", "3.32.25-rc")
	equal("3.4", "3.4.0")
	equal("3.01", "3.1")
	less("3.abc", "3.1")
	huge := "3." + strings.Repeat("9", 40)
	less(huge, "3.0")
	// MoltenRegistrations sorts with this order; the last entry is the
	// version an unread Cursor uses for the daemon protocol.
	got := []string{"10.0.0", "3.32.25-rc", "3.4.0", "3.32.25"}
	for i := 0; i < len(got); i++ {
		for j := i + 1; j < len(got); j++ {
			if compareCursorVersion(got[j], got[i]) < 0 {
				got[i], got[j] = got[j], got[i]
			}
		}
	}
	want := []string{"3.4.0", "3.32.25-rc", "3.32.25", "10.0.0"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}
