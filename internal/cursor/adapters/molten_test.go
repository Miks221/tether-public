package adapters_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
)

func TestMoltenForVersions(t *testing.T) {
	if adapters.MoltenFor("3.32.25") == nil {
		t.Fatal("3.32.25 has no Molten spec")
	}
	if got := adapters.MoltenFor("3.32.24"); got != nil {
		t.Fatal("3.32.24 registered a Molten spec")
	}
	if got := adapters.MoltenFor("3.23.12"); got != nil {
		t.Fatal("3.23.12 registered a Molten spec")
	}
	if got := adapters.MoltenFor(""); got != nil {
		t.Fatal("empty version registered a Molten spec")
	}
	src, err := os.ReadFile(repoFile(t, filepath.Join("cmd", "tether", "cursor.go")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"`) {
		t.Fatal("cmd/tether/cursor.go does not blank-import the 3.32.25 Molten spec")
	}
}

func TestMoltenSpecsListsEveryRegistration(t *testing.T) {
	all := adapters.MoltenSpecs()
	if len(all) != 1 || all[0] != adapters.MoltenFor("3.32.25") {
		t.Fatalf("MoltenSpecs %v, want the 3.32.25 spec alone", all)
	}
	all[0] = nil
	if adapters.MoltenSpecs()[0] == nil {
		t.Fatal("MoltenSpecs handed out the registry itself")
	}
}

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, rel)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
