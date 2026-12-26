package claude

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

const fixtureID = "150534d6-f7e2-4dd3-9085-ac686da12438"

func TestMagpieModels(t *testing.T) {
	models := parseModels("  Group\n alpha/luna   Luna title  none/low/high/max\n  b/luna  high\n  c/auto   Auto\n http://localhost:4000/v1  text\n --x/foo\n alpha/luna\n")
	if len(models) != 3 || models[0].ID != "alpha/luna" || !slices.Equal(models[0].Efforts, []string{"low", "high", "max"}) || len(models[1].Efforts) != 1 || len(models[2].Efforts) != 0 {
		t.Fatalf("catalog: %+v", models)
	}
	if !supports(models, "alpha/luna", "max") || supports(models, "alpha/luna", "none") || supports(models, "b/luna", "low") || supports(models, "other/luna", "") {
		t.Fatal("invalid provider or effort accepted")
	}
}

func TestHistory(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-example")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"Hello\nprivate"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private"},{"type":"text","text":"Reply"}],"model":"provider/model"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"private"}]}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":"private"}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":"private"}`,
	}
	for index := range lines {
		lines[index] += `,"sessionId":"` + fixtureID + `","cwd":"/tmp/example"}`
	}
	file := filepath.Join(dir, fixtureID+".jsonl")
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	reader := Client{Home: home}
	rows, err := reader.List(t.Context(), 10, "")
	if err != nil || len(rows) != 1 || rows[0].Title != "Hello" {
		t.Fatalf("rows: %v %v", rows, err)
	}
	record, err := reader.Read(t.Context(), fixtureID, db.ReadOptions{AfterRowID: 1})
	if err != nil || record.Model != "provider/model" || len(record.Page.Bubbles) != 1 || record.Page.Bubbles[0].Text != "Reply" {
		t.Fatalf("record: %+v %v", record, err)
	}
	if record.Title != "Hello" {
		t.Fatal("notification title includes body")
	}
	lines = append(lines, `{"type":"custom-title","sessionId":"`+fixtureID+`","customTitle":"Renamed"}`)
	if err = os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err = reader.List(t.Context(), 10, "")
	if err != nil || len(rows) != 1 || rows[0].Title != "Renamed" {
		t.Fatal("missing custom title")
	}
	if _, err = reader.Read(t.Context(), "../"+fixtureID, db.ReadOptions{}); err == nil {
		t.Fatal("invalid id")
	}
	if err = os.Rename(file, filepath.Join(home, "outside")); err != nil {
		t.Fatal(err)
	}
	if os.Symlink(filepath.Join(home, "outside"), file) == nil {
		if _, err = reader.Read(t.Context(), fixtureID, db.ReadOptions{}); err == nil {
			t.Fatal("symlink")
		}
	}
}
