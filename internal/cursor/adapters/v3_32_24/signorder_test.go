package v3_32_24

import (
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
)

func TestSignOrderRegisteredForTheseBuilds(t *testing.T) {
	old, ok := adapters.For("3.23.12")
	if !ok || old.SignOrder != nil {
		t.Fatal("3.23.12 registers no sign order")
	}
	for _, v := range Builds {
		a, ok := adapters.For(v)
		if !ok || a.SignOrder == nil {
			t.Fatalf("%s has no sign order", v)
		}
		slots := a.SignOrder()
		if len(slots) != len(SignOrder()) || slots[len(slots)-1].Rel != "." {
			t.Fatalf("%s %+v", v, slots)
		}
	}
	var libs bool
	for _, s := range SignOrder() {
		if s.Rel == "Contents/Frameworks/Electron Framework.framework/Versions/A/Libraries" && s.Files {
			libs = true
		}
		if strings.HasSuffix(s.Rel, "/Libraries") && !strings.Contains(s.Rel, "/Versions/A/") {
			t.Fatalf("symlink path in order: %s", s.Rel)
		}
	}
	if !libs {
		t.Fatal("libraries slot missing")
	}
}
