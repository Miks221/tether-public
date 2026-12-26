package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

func TestStepsMapping(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "steps.json"))
	if err != nil {
		t.Fatal(err)
	}
	var steps []Step
	if err := json.Unmarshal(raw, &steps); err != nil {
		t.Fatal(err)
	}
	rows := Rows(steps)
	if len(rows) < 5 {
		t.Fatalf("rows %d", len(rows))
	}
	joined := ""
	for _, r := range rows {
		joined += r.Role + "/" + r.Text
		if r.Tool != nil {
			joined += r.Tool.Name + "/" + r.Tool.Summary
		}
	}
	if strings.Contains(joined, "THIS OUTPUT") || strings.Contains(joined, "THIS FILE") || strings.Contains(joined, "package main") {
		t.Fatalf("tool output leaked: %s", joined)
	}
	if rows[0].Role != "user" || rows[0].Text != "please list files" || rows[0].RowID != 1 {
		t.Fatalf("user row %+v", rows[0])
	}
	if rows[1].Role != "assistant" || !strings.Contains(rows[1].Text, "Listing") {
		t.Fatalf("planner %+v", rows[1])
	}
	var sawCmd, sawView, sawErr, sawAsk bool
	for _, r := range rows {
		if r.Tool != nil && r.Tool.Name == "run_command" {
			sawCmd = true
			if r.Tool.Summary != "list the tree" {
				t.Fatalf("command summary %q", r.Tool.Summary)
			}
		}
		if r.Tool != nil && r.Tool.Name == "view_file" {
			sawView = true
			if !strings.Contains(r.Tool.Summary, "main.go") {
				t.Fatalf("view summary %q", r.Tool.Summary)
			}
		}
		if strings.Contains(r.Text, "NETWORK") || strings.Contains(r.Text, "could not be reached") {
			sawErr = true
		}
		if strings.Contains(r.Text, "Which branch") {
			sawAsk = true
		}
	}
	if !sawCmd || !sawView || !sawErr || !sawAsk {
		t.Fatalf("missing mapped rows cmd=%v view=%v err=%v ask=%v in %s", sawCmd, sawView, sawErr, sawAsk, joined)
	}
	for _, st := range steps {
		if skipStep(st.Type) && stepName(st.Type) != "checkpoint" {
			continue
		}
	}
	// thinking-only planner is not a text row; checkpoint is skipped
	for _, r := range rows {
		if r.Text == "still thinking" {
			t.Fatal("thinking-only planner became a row")
		}
	}

	sum := TrajectorySummary{
		CascadeID:    "parent01",
		WaitingSteps: []StepWithIndex{{StepIndex: 8, Step: steps[len(steps)-1]}},
	}
	asks := InteractionAsks("parent01", sum)
	if len(asks) != 1 || asks[0].Kind != "permission" || asks[0].Options[0].ID != "allow" {
		t.Fatalf("asks %+v", asks)
	}
}

func TestLiveStepKinds(t *testing.T) {
	raw := `[
	 {"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"CORTEX_STEP_STATUS_DONE",
	  "metadata":{"createdAt":"2026-11-28T09:46:45.531833Z"},"userInput":{"items":[{"text":"synthetic ask"}]}},
	 {"type":"CORTEX_STEP_TYPE_SYSTEM_MESSAGE","status":"CORTEX_STEP_STATUS_DONE","systemMessage":{"message":"SYSTEM TEXT MUST NOT APPEAR"}},
	 {"type":"CORTEX_STEP_TYPE_GENERIC","status":"CORTEX_STEP_STATUS_DONE",
	  "generic":{"args":{"focus":"x"},"result":{"stepRenderInfo":{"hidden":true,"title":"HIDDEN TITLE"}}}},
	 {"type":"CORTEX_STEP_TYPE_GENERIC","status":"CORTEX_STEP_STATUS_DONE",
	  "metadata":{"createdAt":"2026-11-28T09:46:50Z"},
	  "generic":{"args":{"focus":"x"},"result":{"stepRenderInfo":{"hidden":false,"title":"Setting up\nthe task","markdown":"MARKDOWN MUST NOT APPEAR"},
	   "result":"RESULT MUST NOT APPEAR","fullOutputUri":"file:///tmp/URI-MUST-NOT-APPEAR"}}},
	 {"type":"CORTEX_STEP_TYPE_GENERIC","status":"CORTEX_STEP_STATUS_DONE",
	  "generic":{"args":{"steps":[{"title":"a"}]},"result":{"stepRenderInfo":{"title":"Updated plan"}}}},
	 {"type":"CORTEX_STEP_TYPE_ERROR_MESSAGE","status":"CORTEX_STEP_STATUS_DONE",
	  "errorMessage":{"error":{"userErrorMessage":"Synthetic user error","modelErrorMessage":"MODEL ERROR MUST NOT APPEAR","shortError":"short one",
	   "fullError":"STACK TRACE MUST NOT APPEAR","errorCode":13,"errorId":"e1"},"shouldShowUser":true}},
	 {"type":"CORTEX_STEP_TYPE_ERROR_MESSAGE","status":"CORTEX_STEP_STATUS_DONE",
	  "errorMessage":{"error":{"shortError":"plan model not specified","fullError":"STACK TRACE MUST NOT APPEAR"}}}
	]`
	var steps []Step
	if err := json.Unmarshal([]byte(raw), &steps); err != nil {
		t.Fatal(err)
	}
	rows := Rows(steps)
	all, _ := json.Marshal(rows)
	for _, leak := range []string{"SYSTEM TEXT", "HIDDEN TITLE", "MARKDOWN", "RESULT MUST", "URI-MUST", "STACK TRACE", "MODEL ERROR"} {
		if strings.Contains(string(all), leak) {
			t.Fatalf("%s leaked: %s", leak, all)
		}
	}
	if len(rows) != 5 {
		t.Fatalf("rows %s", all)
	}
	if rows[0].CreatedAt != 1795859205531 || rows[0].RowID != 1 {
		t.Fatalf("user row time %+v", rows[0])
	}
	if r := rows[1]; r.Tool == nil || r.Tool.Name != "task" || r.Tool.Summary != "Setting up the task" || r.RowID != 4 || r.CreatedAt != 1795859210000 {
		t.Fatalf("task row %+v", r)
	}
	if r := rows[2]; r.Tool == nil || r.Tool.Name != "plan" || r.Tool.Summary != "Updated plan" || r.CreatedAt != 0 {
		t.Fatalf("plan row %+v", r)
	}
	if r := rows[3]; r.Role != "assistant" || r.Text != "Synthetic user error" {
		t.Fatalf("error row %+v", r)
	}
	if r := rows[4]; r.Text != "plan model not specified" {
		t.Fatalf("short error row %+v", r)
	}

	running := []Step{
		{Type: "CORTEX_STEP_TYPE_USER_INPUT", Status: "CORTEX_STEP_STATUS_DONE"},
		{Type: "CORTEX_STEP_TYPE_GENERIC", Status: "CORTEX_STEP_STATUS_RUNNING", Generic: steps[4].Generic},
	}
	if a := ActivityOf(running); a.Kind != "tool" || a.Name != "plan" || a.Summary != "Updated plan" {
		t.Fatalf("activity %+v", a)
	}
	running[1].Generic = steps[2].Generic
	if a := ActivityOf(running); a.Kind != "working" {
		t.Fatalf("hidden generic activity %+v", a)
	}
}

func TestParentsKeyByCascadeID(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "trajectories.json"))
	if err != nil {
		t.Fatal(err)
	}
	var resp GetAllTrajectoriesResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	parents, skipped := resp.Parents()
	if len(parents) != 2 || !skipped["subagent1"] || !skipped["browser01"] {
		t.Fatalf("parents %v skipped %v", parents, skipped)
	}
	p, ok := parents["parent01"]
	if !ok || p.CascadeID != "parent01" || p.TrajectoryID != "t-parent01" {
		t.Fatalf("parent01 %+v", p)
	}
	if got := ListItem(p).ID; got != "parent01" {
		t.Fatalf("list id %q", got)
	}
	if got := InteractionTrajectoryID(p); got != "t-parent01" {
		t.Fatalf("interaction trajectory id %q", got)
	}
	p.TrajectoryID = ""
	if got := InteractionTrajectoryID(p); got != "parent01" {
		t.Fatalf("interaction id fallback %q", got)
	}
}

func TestModelsOf(t *testing.T) {
	var data GetModelConfigDataResponse
	if err := json.Unmarshal([]byte(`{"clientModelConfigs":[
		{"label":"A","modelOrAlias":{"model":"MODEL_A"},"isRecommended":true},
		{"label":"B","modelOrAlias":{"model":"MODEL_B"}},
		{"label":"C","modelOrAlias":{"model":"MODEL_C"},"disabled":true}],
		"defaultOverrideModelConfig":{"modelOrAlias":{"model":"MODEL_B"}}}`), &data); err != nil {
		t.Fatal(err)
	}
	models := ModelsOf(data.ClientModelConfigs, data.DefaultOverrideModelConfig.ModelOrAlias)
	if len(models) != 2 || models[0].ID != "MODEL_A" || models[0].Default || !models[1].Default {
		t.Fatalf("override default %+v", models)
	}
	if got := string(DefaultModel(models)); got != `{"model":"MODEL_B"}` {
		t.Fatalf("default raw %s", got)
	}
	models = ModelsOf(data.ClientModelConfigs, nil)
	if !models[0].Default || models[1].Default {
		t.Fatalf("recommended default %+v", models)
	}
	models = ModelsOf(data.ClientModelConfigs, json.RawMessage(`{"model":"MODEL_C"}`))
	if !models[0].Default {
		t.Fatalf("disabled override falls back to recommended %+v", models)
	}
	if DefaultModel(ModelsOf(data.ClientModelConfigs[1:2], nil)) != nil {
		t.Fatal("no override and none recommended must have no default")
	}
}

func TestMergeList(t *testing.T) {
	offline := []db.Conversation{
		{ID: "loaded01", Title: "Db title", Workspace: "/db", UpdatedAt: 10, Status: "completed", Offline: true},
		{ID: "unload01", Title: "Old", UpdatedAt: 5, Status: "completed", Offline: true},
		{ID: "child001", Title: "Hidden", UpdatedAt: 50, Status: "completed", Offline: true},
	}
	hub := []db.Conversation{
		{ID: "loaded01", Title: "Untitled", UpdatedAt: 20, Status: "generating", Generating: true, LastRowID: 7},
		{ID: "hubonly1", Title: "New", UpdatedAt: 30, Status: "completed"},
	}
	got := MergeList(hub, map[string]bool{"child001": true}, offline)
	if len(got) != 3 || got[0].ID != "hubonly1" || got[1].ID != "loaded01" || got[2].ID != "unload01" {
		t.Fatalf("merge %+v", got)
	}
	if c := got[1]; c.Title != "Db title" || c.Workspace != "/db" || !c.Generating || c.UpdatedAt != 20 || c.LastRowID != 7 || c.Offline {
		t.Fatalf("loaded %+v", c)
	}
	if c := got[2]; c.Offline || c.Generating || c.Status != "completed" {
		t.Fatalf("unloaded %+v", c)
	}
}

func TestOfflineList(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, summariesDB)
	openOfflineDB(t, path, []offlineRow{
		{id: "parent01", title: "Main", last: int64(1730000000), uris: `["file:///tmp/ag-proj"]`, parent: "", depth: 0},
		{id: "child001", title: "Child", last: int64(1730000001), uris: `[]`, parent: "parent01", depth: 1},
		{id: "nest0001", title: "Nested", last: int64(1730000002), uris: `[]`, parent: "", depth: 2},
	})
	list, err := OfflineList(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != "parent01" || list[0].Title != "Main" {
		t.Fatalf("offline %+v", list)
	}
	if list[0].Workspace != "/tmp/ag-proj" && !strings.Contains(list[0].Workspace, "ag-proj") {
		t.Fatalf("folder %q", list[0].Workspace)
	}
	if !list[0].Offline || list[0].Generating {
		t.Fatalf("offline flag %+v", list[0])
	}
}

func TestQuestionResponses(t *testing.T) {
	ask := Ask{Questions: []Question{
		{Question: "Color?", Options: []QuestionOpt{{ID: "red", Text: "Red"}, {ID: "blue", Text: "Blue"}}},
		{Question: "Size?", Options: []QuestionOpt{{ID: "s", Text: "S"}, {ID: "l", Text: "L"}}, IsMultiSelect: true},
	}}
	got, err := QuestionResponses(ask, []AskAnswer{{OptionIDs: []string{"red"}}, {OptionIDs: []string{"s", "l"}}}, "", "")
	if err != nil || len(got) != 2 || got[0].Question != "Color?" || got[1].Question != "Size?" || len(got[1].SelectedOptionIDs) != 2 {
		t.Fatalf("multi %+v %v", got, err)
	}
	if _, err := QuestionResponses(ask, []AskAnswer{{OptionIDs: []string{"nope"}}, {Text: "x"}}, "", ""); err == nil {
		t.Fatal("foreign option")
	}
	one := Ask{Questions: []Question{{Question: "Color?", Options: []QuestionOpt{{ID: "red", Text: "Red"}}}}}
	got, err = QuestionResponses(one, nil, "red", "")
	if err != nil || len(got) != 1 || got[0].Question != "Color?" || got[0].SelectedOptionIDs[0] != "red" {
		t.Fatalf("one %+v %v", got, err)
	}
}
