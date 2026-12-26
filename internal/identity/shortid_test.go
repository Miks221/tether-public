package identity

import (
	"strings"
	"testing"
)

func TestShortIDs(t *testing.T) {
	a := "dev_" + strings.Repeat("C", 18) + "ZAAAAA"
	b := "dev_" + strings.Repeat("D", 18) + "QAAAAA"
	c := "dev_" + strings.Repeat("E", 24)
	d := "dev_" + strings.Repeat("F", 24)

	one := ShortIDs([]string{c})
	if one[c] != "EEEE" || len(one) != 1 {
		t.Fatalf("unique id: %v", one)
	}
	again := ShortIDs([]string{c, c, "nope", "dev_not-an-id", "dev_" + strings.Repeat("e", 24), "dev_" + strings.Repeat("0", 24)})
	if len(again) != 1 || again[c] != "EEEE" {
		t.Fatalf("duplicates and malformed ids: %v", again)
	}

	got := ShortIDs([]string{b, c, a, d})
	want := ShortIDs([]string{d, a, c, b})
	if len(got) != 4 || len(want) != 4 {
		t.Fatalf("len %v %v", got, want)
	}
	for id, short := range got {
		if want[id] != short {
			t.Fatalf("order changed %s: %q %q", id, short, want[id])
		}
	}
	if got[a] != "ZAAAAA" || got[b] != "QAAAAA" {
		t.Fatalf("collision should lengthen to 6: %v", got)
	}
	if got[c] != "EEEE" || got[d] != "FFFF" {
		t.Fatalf("a device that does not collide stays at 4: %v", got)
	}

	// last 5 collide, the 6th character differs: length 5 is not enough
	left := "dev_" + strings.Repeat("A", 19) + "BAAAA"
	right := "dev_" + strings.Repeat("C", 19) + "DAAAA"
	pair := ShortIDs([]string{left, right, c})
	if pair[left] != "BAAAA" || pair[right] != "DAAAA" || pair[c] != "EEEE" {
		t.Fatalf("length 5: %v", pair)
	}
	if pair[left] == "AAAA" || pair[right] == "AAAA" || pair[c] == "AAAA" {
		t.Fatal("a colliding 4-character suffix was kept")
	}
}
