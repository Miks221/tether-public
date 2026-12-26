package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestChildIDsKeepsTheFirstValidOnes(t *testing.T) {
	ids := []string{"bad id", "c-side", "c-side"}
	for i := 0; i < 40; i++ {
		ids = append(ids, fmt.Sprintf("c%02d", i))
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	got := childIDs(string(raw))
	if len(got) != relatedCap || got[0] != "c-side" || got[1] != "c00" {
		t.Fatalf("got %d ids, first %q %q", len(got), first(got), second(got))
	}
	if childIDs(`{"a":1}`) != nil || childIDs("") != nil || childIDs(`"c-side"`) != nil {
		t.Fatal("a cell that is not an array must yield no ids")
	}
}

func first(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func second(ids []string) string {
	if len(ids) < 2 {
		return ""
	}
	return ids[1]
}

func TestClipTitleDropsControlsAndExtraRunes(t *testing.T) {
	if got := clipTitle(" Side\nTitle\x7f "); got != "SideTitle" {
		t.Fatalf("controls: %q", got)
	}
	long := strings.Repeat("名", 81)
	if got := clipTitle(long); got != strings.Repeat("名", 80) {
		t.Fatalf("len %d", len([]rune(got)))
	}
}

// Side chats and subagents are named on the parent record. Best-of-n,
// archived, missing and invalid ids stay out. Opening a side chat or a
// subagent names its parent. A best-of-n child does not.
func TestRelatedReadsSideChatsAndSubagents(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c-main", "Main talk", "", 5_000, "completed", 2, false)
	f.rewrite(t, "c-main", map[string]any{
		"subagentComposerIds": []string{"c-side", "bad id", "c-side", "c-task", "c-best", "c-arch", "c-gone", "c-plain"},
	})
	f.composer(t, "c-side", "Side\nTitle", "", 4_000, "completed", 1, false)
	f.rewrite(t, "c-side", map[string]any{
		"subagentInfo":        map[string]any{"parentComposerId": "c-main", "subagentTypeName": "side-chat"},
		"generatingBubbleIds": []string{"b1"},
		"name":                strings.Repeat("名", 81),
	})
	f.composer(t, "c-task", "Task title", "", 3_000, "completed", 1, false)
	f.rewrite(t, "c-task", map[string]any{
		"subagentInfo":    map[string]any{"parentComposerId": "c-main", "subagentTypeName": "explore"},
		"unfinishedRunAt": 1,
	})
	f.composer(t, "c-best", "Best of several", "", 2_000, "completed", 1, false)
	f.rewrite(t, "c-best", map[string]any{
		"isBestOfNSubcomposer": true,
		"subagentInfo":         map[string]any{"parentComposerId": "c-main"},
	})
	f.composer(t, "c-arch", "Archived talk", "", 1_000, "completed", 1, false)
	f.rewrite(t, "c-arch", map[string]any{"isArchived": true, "subagentInfo": map[string]any{"parentComposerId": "c-main"}})
	f.composer(t, "c-plain", "Plain child", "", 500, "completed", 1, false)
	r := openReader(t, f.path)

	got, err := r.Related(context.Background(), "c-main")
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != "" || got.Title != "" || got.Parent != nil {
		t.Fatalf("a main conversation has no parent: %+v", got)
	}
	want := []RelatedItem{
		{ID: "c-side", Title: strings.Repeat("名", 80), Kind: kindSide, Generating: true},
		{ID: "c-task", Title: "Task title", Kind: kindSubagent, Generating: true},
		{ID: "c-plain", Title: "Plain child", Kind: kindSubagent},
	}
	if strings.Join(itemLine(got.Items), "\n") != strings.Join(itemLine(want), "\n") {
		t.Fatalf("items:\n%s", strings.Join(itemLine(got.Items), "\n"))
	}

	side, err := r.Related(context.Background(), "c-side")
	if err != nil {
		t.Fatal(err)
	}
	if side.Kind != kindSide || side.Title != strings.Repeat("名", 80) || side.Parent == nil || side.Parent.ID != "c-main" || side.Parent.Title != "Main talk" || len(side.Items) != 0 {
		t.Fatalf("side: %+v", side)
	}
	task, err := r.Related(context.Background(), "c-task")
	if err != nil {
		t.Fatal(err)
	}
	if task.Kind != kindSubagent || task.Parent == nil || task.Parent.ID != "c-main" || task.Parent.Title != "Main talk" {
		t.Fatalf("task: %+v", task)
	}
	best, err := r.Related(context.Background(), "c-best")
	if err != nil {
		t.Fatal(err)
	}
	if best.Kind != "" || best.Parent != nil || len(best.Items) != 0 {
		t.Fatalf("best-of-n: %+v", best)
	}
	missing, err := r.Related(context.Background(), "c-gone")
	if err != nil {
		t.Fatal(err)
	}
	if missing.Kind != "" || missing.Parent != nil || len(missing.Items) != 0 {
		t.Fatalf("missing: %+v", missing)
	}
	if _, err := r.Related(context.Background(), "bad id"); !errors.Is(err, ErrBadID) {
		t.Fatalf("bad id: %v", err)
	}
}

// Cursor names a side chat only on the side chat itself: the parent's
// subagentComposerIds holds its subagents. composerHeaders carries the
// side chat's subagentInfo, so Related finds it there. An archived one, and
// one of another parent, stay out; one listed both ways appears once.
func TestRelatedFindsSideChatsInComposerHeaders(t *testing.T) {
	f := newFixture(t)
	if _, err := f.w.Exec(`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER,
		lastUpdatedAt INTEGER, isArchived INTEGER, isSubagent INTEGER, recency INTEGER, checkpointAt INTEGER, value TEXT, subagentTypeName TEXT)`); err != nil {
		t.Fatal(err)
	}
	header := func(id, parent, typeName string, created int, archived int) {
		t.Helper()
		value, _ := json.Marshal(map[string]any{"composerId": id, "subagentInfo": map[string]any{"parentComposerId": parent, "subagentTypeName": typeName}})
		if _, err := f.w.Exec(`INSERT INTO composerHeaders (composerId, createdAt, isArchived, isSubagent, value, subagentTypeName) VALUES (?, ?, ?, 1, ?, ?)`,
			id, created, archived, string(value), typeName); err != nil {
			t.Fatal(err)
		}
	}
	f.composer(t, "c-main", "Main talk", "", 5_000, "completed", 2, false)
	f.rewrite(t, "c-main", map[string]any{"subagentComposerIds": []string{"c-task", "c-both"}})
	for _, c := range []struct{ id, title, typeName string }{
		{"c-task", "Task", "explore"}, {"c-late", "Later side", "side-chat"}, {"c-early", "Early side", "side-chat"},
		{"c-both", "Listed twice", "side-chat"}, {"c-gone", "Archived side", "side-chat"}, {"c-other", "Other side", "side-chat"},
	} {
		f.composer(t, c.id, c.title, "", 1_000, "completed", 1, false)
		parent := "c-main"
		if c.id == "c-other" {
			parent = "c-elsewhere"
		}
		f.rewrite(t, c.id, map[string]any{"subagentInfo": map[string]any{"parentComposerId": parent, "subagentTypeName": c.typeName}})
	}
	header("c-task", "c-main", "explore", 1, 0)
	header("c-late", "c-main", "side-chat", 30, 0)
	header("c-early", "c-main", "side-chat", 10, 0)
	header("c-both", "c-main", "side-chat", 20, 0)
	header("c-gone", "c-main", "side-chat", 15, 1)
	header("c-other", "c-elsewhere", "side-chat", 5, 0)
	r := openReader(t, f.path)

	got, err := r.Related(context.Background(), "c-main")
	if err != nil {
		t.Fatal(err)
	}
	want := []RelatedItem{
		{ID: "c-task", Title: "Task", Kind: kindSubagent},
		{ID: "c-both", Title: "Listed twice", Kind: kindSide},
		{ID: "c-early", Title: "Early side", Kind: kindSide},
		{ID: "c-late", Title: "Later side", Kind: kindSide},
	}
	if strings.Join(itemLine(got.Items), "\n") != strings.Join(itemLine(want), "\n") {
		t.Fatalf("items:\n%s", strings.Join(itemLine(got.Items), "\n"))
	}
	side, err := r.Related(context.Background(), "c-early")
	if err != nil || side.Kind != kindSide || side.Parent == nil || side.Parent.ID != "c-main" || len(side.Items) != 0 {
		t.Fatalf("side: %+v %v", side, err)
	}
}

func itemLine(items []RelatedItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = fmt.Sprintf("%s %s %s %v", it.ID, it.Kind, it.Title, it.Generating)
	}
	return out
}
