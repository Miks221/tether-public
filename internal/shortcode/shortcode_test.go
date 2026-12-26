package shortcode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "app", "shortcode-families.json"))
	if err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	if err := Load(b); err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestLoadRejectsATableWithoutTheEffortGrammar(t *testing.T) {
	if err := Load([]byte(`{}`)); err == nil {
		t.Fatal("an empty table loaded")
	}
	if _, ok := Parse("g47xhf"); !ok {
		t.Fatal("a rejected table replaced the installed one")
	}
}

func TestUnloadedTableDoesNotApply(t *testing.T) {
	mu.Lock()
	prev := current
	current = nil
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		current = prev
		mu.Unlock()
	})
	if _, ok := Parse("g47xhf hi"); ok {
		t.Fatal("parse without a table")
	}
	got := Resolve("g47xhf hi", nil)
	if got.Applies || got.Text != "g47xhf hi" {
		t.Fatalf("%+v", got)
	}
}

func TestEveryFamilyParses(t *testing.T) {
	families := []string{
		"o", "f", "s", "hk", "g", "sol", "a", "t", "lu", "cx", "pm", "pn", "p",
		"n", "c", "ar", "hy", "fl", "gp", "w", "sp", "dp", "d", "k", "glm", "mm", "q",
	}
	for _, f := range families {
		got, ok := Parse(f + "1")
		if !ok || got.Family != f || got.Version != "1" || got.Effort != "" || got.Fast {
			t.Errorf("%s1 -> %+v ok=%v", f, got, ok)
		}
	}
	efforts := []struct {
		in, effort string
		fast       bool
	}{
		{"g1n", "none", false},
		{"g1min", "minimal", false},
		{"g1l", "low", false},
		{"g1m", "medium", false},
		{"g1h", "high", false},
		{"g1xh", "xhigh", false},
		{"g1max", "max", false},
		{"g1u", "ultra", false},
		{"g1f", "", true},
		{"g1xhf", "xhigh", true},
		{"g1maxf", "max", true},
		{"g1minf", "minimal", true},
		{"g1mf", "medium", true},
	}
	for _, c := range efforts {
		got, ok := Parse(c.in)
		if !ok || got.Effort != c.effort || got.Fast != c.fast || got.Version != "1" {
			t.Errorf("%s -> %+v ok=%v", c.in, got, ok)
		}
	}
	if _, ok := Parse("approve g1"); !ok {
		t.Fatal("approve does not select the next word")
	}
	if got, ok := Parse("APPROVE g1h"); !ok || got.Effort != "high" {
		t.Fatalf("APPROVE -> %+v ok=%v", got, ok)
	}
}

func TestVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc vectorDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) < 40 {
		t.Fatalf("%d cases", len(doc.Cases))
	}
	seen := map[string]bool{}
	for _, c := range doc.Cases {
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("case name %q", c.Name)
		}
		seen[c.Name] = true
		models, ok := doc.Catalogs[c.Catalog]
		if !ok {
			t.Fatalf("%s: catalog %q", c.Name, c.Catalog)
		}
		checkCase(t, c, models)
	}
}

func checkCase(t *testing.T, c vectorCase, models []Model) {
	t.Helper()
	gotCode, ok := Parse(c.Text)
	if c.Want.Code == nil {
		if ok {
			t.Errorf("%s: parsed %+v", c.Name, gotCode)
		}
	} else if !ok || gotCode != *c.Want.Code {
		t.Errorf("%s: code %+v ok=%v, want %+v", c.Name, gotCode, ok, c.Want.Code)
	}
	got := Resolve(c.Text, models)
	if got.Applies != c.Want.Applies || got.Text != c.Want.Text || got.Model != c.Want.Model ||
		got.Effort != c.Want.Effort || got.EffortParam != c.Want.EffortParam || !sameFast(got.Fast, c.Want.Fast) {
		t.Errorf("%s:\n got %+v fast=%s\nwant %+v", c.Name, got, fastText(got.Fast), c.Want)
	}
	choice, ok := got.Choice()
	if ok != c.Want.Applies {
		t.Errorf("%s: choice ok %v", c.Name, ok)
	}
	if ok && (choice.Model != c.Want.Model || choice.Effort != c.Want.Effort || !sameFast(choice.Fast, c.Want.Fast)) {
		t.Errorf("%s: choice %+v", c.Name, choice)
	}
}

func sameFast(got, want *bool) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func fastText(v *bool) string {
	if v == nil {
		return "nil"
	}
	if *v {
		return "true"
	}
	return "false"
}

type vectorDoc struct {
	Catalogs map[string][]Model `json:"catalogs"`
	Cases    []vectorCase       `json:"cases"`
}

type vectorCase struct {
	Name    string     `json:"name"`
	Text    string     `json:"text"`
	Catalog string     `json:"catalog"`
	Want    vectorWant `json:"want"`
}

type vectorWant struct {
	Applies     bool   `json:"applies"`
	Text        string `json:"text"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	EffortParam string `json:"effort_param"`
	Fast        *bool  `json:"fast"`
	Code        *Code  `json:"code"`
}
