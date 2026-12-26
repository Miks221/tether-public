package web

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestPWAActivityWords runs the page's activity wording (activity.js) under
// node: each host's tool names reach Cursor's verbs, a run of calls is said
// in Cursor's group sentence, a thought says how long it took by Cursor's
// rule, and the live line follows what a node reports (and, from an older
// node, the generating flag alone).
func TestPWAActivityWords(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS activity checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "activity.mjs"))
	activity, _ := filepath.Abs(filepath.Join("app", "activity.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, activity).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node activity.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	type row struct {
		Verb    string `json:"verb"`
		Details string `json:"details"`
		Full    string `json:"full"`
		Kind    string `json:"kind"`
		Failed  bool   `json:"failed"`
		Loading bool   `json:"loading"`
	}
	var got struct {
		Cursor      map[string]*string `json:"cursor"`
		Codex       map[string]*string `json:"codex"`
		Kiro        map[string]*string `json:"kiro"`
		DSH         map[string]*string `json:"dsh"`
		Antigravity map[string]*string `json:"antigravity"`
		UnknownHost string             `json:"unknownHost"`
		Words       map[string]any     `json:"words"`
		Groups      map[string]string  `json:"groups"`
		Durations   []string           `json:"durations"`
		Tenth       string             `json:"tenth"`
		Thought     []string           `json:"thought"`
		Activity    struct {
			Tool            row     `json:"tool"`
			Read            string  `json:"read"`
			UnknownTool     string  `json:"unknownTool"`
			Thinking        row     `json:"thinking"`
			Working         row     `json:"working"`
			Background      row     `json:"background"`
			UnknownKind     string  `json:"unknownKind"`
			ToolWithoutName string  `json:"toolWithoutName"`
			None            *string `json:"none"`
			NotAnObject     *string `json:"notAnObject"`
		} `json:"activity"`
		Steps []*struct {
			Said    string `json:"said"`
			Loading bool   `json:"loading"`
		} `json:"steps"`
		Counts          map[string]int `json:"counts"`
		CountsOfNothing map[string]int `json:"countsOfNothing"`
		Verbs           int            `json:"verbs"`
		Filler          string         `json:"filler"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}

	// every host's names reach Cursor's cases; a name no table has is null
	kinds := func(host string, have map[string]*string, want map[string]string) {
		t.Helper()
		if len(have) != len(want) {
			t.Errorf("%s: %d names checked, want %d", host, len(have), len(want))
		}
		for name, kind := range want {
			h, ok := have[name]
			if !ok {
				t.Errorf("%s: %s was not checked", host, name)
				continue
			}
			if kind == "" && h != nil || kind != "" && (h == nil || *h != kind) {
				said := "unknown"
				if h != nil {
					said = *h
				}
				t.Errorf("%s: %s is %s, want %q (empty: unknown)", host, name, said, kind)
			}
		}
	}
	kinds("cursor", got.Cursor, map[string]string{
		"read_file": "read", "read_file_v2": "read", "Read": "read",
		"run_terminal_cmd": "shell", "run_terminal_command_v2": "shell", "Shell": "shell",
		"edit_file": "edit", "search_replace": "edit", "StrReplace": "edit", "Write": "edit",
		"delete_file": "delete", "Delete": "delete",
		"grep_search": "grep", "Grep": "grep", "ripgrep_raw_search": "grep",
		"file_search": "glob", "glob_file_search": "glob", "Glob": "glob",
		"list_dir": "ls", "codebase_search": "semSearch",
		"web_search": "webSearch", "WebSearch": "webSearch", "WebFetch": "webFetch",
		"todo_write": "updateTodos", "TodoWrite": "updateTodos", "read_lints": "readLints",
		"task": "task", "Task": "task", "create_plan": "createPlan", "ask_question": "askQuestion", "switch_mode": "switchMode",
		"mcp_synthetic_do": "mcp", "MCP:synthetic": "mcp", "synthetic_tool": "",
		// Cursor 3.23.12's hooks: its executors' names, and the task tool's by model
		"List": "ls", "Fetch": "fetch", "ReadLints": "readLints", "WriteShellStdin": "writeShellStdin", "ListMcpResources": "listMcpResources",
		"FetchMcpResource": "readMcpResource", "ComputerUse": "computerUse", "RecordScreen": "recordScreen", "Subagent": "task", "mcp_task": "task", "Edit": "edit",
	})
	kinds("codex", got.Codex, map[string]string{
		"shell": "shell", "shell_command": "shell", "exec_command": "shell", "edit": "edit", "apply_patch": "edit",
		"web_search": "webSearch", "view_image": "read", "subagent": "task", "update_plan": "updateTodos", "write_stdin": "writeShellStdin",
		"local_shell": "shell", "spawn_agent": "task", "send_input": "sendToAgent", "send_message": "sendToAgent", "followup_task": "sendToAgent",
		"wait_agent": "await", "wait": "await", "close_agent": "stopAgent", "interrupt_agent": "stopAgent", "list_agents": "getAgentStatus",
		"request_user_input": "askQuestion", "image_generation": "generateImage", "tool_search": "getMcpTools", "mcp__synthetic__lookup": "mcp", "js_repl": "",
		"synthetic.lookup": "mcp", "synthetic_tool": "",
		"read_file": "read", // not Codex's own name: taken from the hosts that have it, which agree
	})
	kinds("kiro", got.Kiro, map[string]string{
		"execute_pwsh": "shell", "executePwsh": "shell", "execute_bash": "shell",
		"str_replace": "edit", "strReplace": "edit", "fs_write": "edit", "fsWrite": "edit",
		"read_file": "read", "readFile": "read", "list_directory": "ls", "grep_search": "grep", "file_search": "glob", "delete_file": "delete",
		"execute": "shell", "read": "read", "edit": "edit", "delete": "delete", "fetch": "fetch", "search": "semSearch",
		"runCommand": "shell", "controlProcess": "shell", "readMultipleFiles": "read", "read_files": "read", "invokeSubAgent": "task", "delegate": "task",
		"discloseContext": "skill", "getDiagnostics": "readLints", "webSearch": "webSearch", "webFetch": "webFetch", "create_hook": "",
		"synthetic_tool": "",
	})
	kinds("dsh", got.DSH, map[string]string{
		"execute": "shell", "read": "read", "write": "edit", "edit": "edit", "ask_user_question": "askQuestion", "run_terminal_cmd": "shell", "synthetic_tool": "",
		"bash": "shell", "pwsh": "shell", "read_image": "read", "str_replace_editor": "edit", "glob": "glob", "grep": "grep", "web_search": "webSearch",
		"web_fetch": "webFetch", "todo_write": "updateTodos", "skill": "skill", "subagent": "task", "spawn_teammate": "createAgent", "send_message": "sendToAgent",
		"interrupt_agent": "stopAgent", "list_agents": "getAgentStatus", "wait_agent": "await", "create_goal": "createGoal", "update_goal": "updateGoal",
		"list_mcp_resources": "listMcpResources", "read_mcp_resource": "readMcpResource", "present": "",
	})
	kinds("antigravity", got.Antigravity, map[string]string{
		"run_command": "shell", "view_file": "read", "task": "task", "plan": "updateTodos", "synthetic_tool": "",
	})
	if got.UnknownHost != "read" {
		t.Errorf("a host the table does not have is read as %q, want Cursor's names", got.UnknownHost)
	}

	// one call: the verb by kind and state, the details from the summary
	// (a file by its name), and a failed call as Cursor's bare imperative
	// with "attempted", its own summary kept for the opened row
	wantWords := map[string]any{
		"shellDone":    "已运行|go test ./...",
		"shellRunning": "正在运行|Build abc1234 for three platforms; check relay-demo",
		"readPath":     "已读取|main.go", "readFull": `C:\w\internal\node\main.go`, "readPlain": "",
		"editPath": "已编辑|style.css", "grep": "已查找|TODO", "glob": "已搜索文件|**/*.go", "ls": "已列出|internal",
		"web": "已搜索网页|synthetic query", "todos": "已更新待办", "task": "已完成任务|synthetic subtask",
		"failed":     map[string]any{"verb": "运行", "details": "没成功", "full": "go test ./...", "kind": "shell", "failed": true, "name": "go test ./..."},
		"failedRead": "读取|没成功", "errored": "编辑|没成功",
		"unknown": "已运行|synthetic_tool synthetic/path.go", "unknownBare": "已运行|synthetic_tool", "unknownRunning": "正在运行|synthetic_tool",
		"mcp": "已运行|synthetic_lookup query one", "codexMcp": "已运行|synthetic.lookup",
		"codexMcpRunning": "正在运行|synthetic.lookup query one", "cursorHookMcp": "正在运行|browser_navigate https://example.invalid",
		"cursorList": "正在列出|internal", "describedShell": "已运行|Lists files in current directory",
		"shellWrap": "已运行|rg --files", "shellWrapQuoted": "已运行|go test ./...", "shellWrapFull": "/bin/zsh -lc rg --files",
		"codexAgents":     "正在等待",
		"dshShellRunning": "正在运行|Build abc1234 for three platforms; check relay-demo", "kiroShellRunning": "正在运行|go test ./...",
		"terminal": "已读取|终端输出", "transcript": "已读取|代理记录", "toolOutput": "已读取|工具输出",
		"skill": "已使用|synthetic-skill", "skillRunning": "正在使用|synthetic-skill", "plainSkillFile": "已读取|SKILL.md",
		"noName": "已运行|工具",
	}
	if !reflect.DeepEqual(got.Words, wantWords) {
		for k, want := range wantWords {
			if !reflect.DeepEqual(got.Words[k], want) {
				t.Errorf("words.%s = %v, want %v", k, got.Words[k], want)
			}
		}
		if len(got.Words) != len(wantWords) {
			t.Errorf("%d words checked, want %d", len(got.Words), len(wantWords))
		}
	}

	// a run of calls in Cursor's group sentence
	wantGroups := map[string]string{
		"mixed": "已查看|3 个文件，运行 6 条命令", "mixedLoading": "正在查看",
		"shells": "已运行|3 条命令", "shellsLoading": "正在运行",
		"oneShell": "已运行|Build abc1234 for three platforms", "oneShellBare": "已运行|命令",
		"oneFile": "已查看|main.go，1 次搜索，运行 1 条命令", "oneFileOneCommand": "已查看|main.go，运行 1 条命令",
		"twoFiles": "已查看|2 个文件，2 次搜索", "oneDirectory": "已查看|internal，2 个文件", "directories": "已查看|2 个目录，1 个文件",
		"searches": "已查看|3 次搜索", "fetches": "已查看|1 次搜索，2 次抓取", "lints": "已查看|2 个文件，代码诊断",
		"edited": "已编辑|main.go，运行 2 条命令", "editedMany": "已编辑|3 个文件，查看 1 个文件，运行 1 条命令",
		"deleted": "已删除|2 个文件，查看 1 个文件", "unresolved": "删除|没成功",
		"agents": "已查看|a.go，2 个子代理", "mcpTools": "已查看|2 个文件，2 个工具", "browser": "已运行|3 次浏览器操作",
		"nothingCounted": "已运行|3 个工具", "oneNothing": "已运行|1 个工具",
		// calls Cursor never groups count as tools, so the line accounts for every call
		"someUncounted": "已查看|1 个工具，运行 2 条命令",
		"borrowedNames": "已编辑|main.go，查看 2 个文件，1 次搜索，运行 2 条命令",
		"kiro":          "已编辑|main.go，查看 1 个文件，运行 2 条命令",
	}
	if !reflect.DeepEqual(got.Groups, wantGroups) {
		for k, want := range wantGroups {
			if got.Groups[k] != want {
				t.Errorf("groups.%s = %q, want %q", k, got.Groups[k], want)
			}
		}
		if len(got.Groups) != len(wantGroups) {
			t.Errorf("%d groups checked, want %d", len(got.Groups), len(wantGroups))
		}
	}

	// a thought: under half a second "briefly", then whole seconds; the
	// tenths form is for a duration whose seconds were given as none
	if want := []string{"片刻", "片刻", "片刻", "片刻", "1 秒", "1 秒", "1 秒", "2 秒", "3 秒", "3 秒", "61 秒"}; !reflect.DeepEqual(got.Durations, want) || got.Tenth != "0.7 秒" {
		t.Errorf("durations %v (want %v), tenths %q", got.Durations, want, got.Tenth)
	}
	if want := []string{"思考了|3 秒", "思考了|片刻", "思考了", "思考了", "思考中"}; !reflect.DeepEqual(got.Thought, want) {
		t.Errorf("thought %v, want %v", got.Thought, want)
	}

	// what a node reports: a tool is its verb in progress, thinking and
	// working Cursor's words, and anything unknown the filler; none is none
	a := got.Activity
	if want := (row{Verb: "正在运行", Details: "Build abc1234 for three platforms; check relay-demo", Loading: true}); a.Tool != want {
		t.Errorf("activity tool %+v, want %+v", a.Tool, want)
	}
	if a.Read != "正在读取|main.go" || a.UnknownTool != "正在运行|synthetic_tool" {
		t.Errorf("activity read %q, unknown tool %q", a.Read, a.UnknownTool)
	}
	if want := (row{Verb: "思考中", Loading: true}); a.Thinking != want {
		t.Errorf("activity thinking %+v", a.Thinking)
	}
	if want := (row{Verb: "正在规划下一步", Loading: true}); a.Working != want || got.Filler != "正在规划下一步" {
		t.Errorf("activity working %+v, filler %q", a.Working, got.Filler)
	}
	if want := (row{Verb: "这一轮已结束，后台子任务还在跑", Loading: true}); a.Background != want {
		t.Errorf("activity background %+v", a.Background)
	}
	if a.UnknownKind != "正在规划下一步" || a.ToolWithoutName != "正在规划下一步" || a.None != nil || a.NotAnObject != nil {
		t.Errorf("activity fallbacks: %q %q %v %v", a.UnknownKind, a.ToolWithoutName, a.None, a.NotAnObject)
	}

	// the live line, step by step: the flag alone (an older node) shows the
	// filler and ends it; the node's activity is the last word, in an event
	// and in a read's reply; a reply that says nothing changes nothing
	wantSteps := []string{"正在规划下一步", "", "正在运行|Build abc1234 for three platforms; check relay-demo", "思考中", "思考中", "正在规划下一步", "", "", ""}
	if len(got.Steps) != len(wantSteps) {
		t.Fatalf("%d steps, want %d", len(got.Steps), len(wantSteps))
	}
	for i, want := range wantSteps {
		s := got.Steps[i]
		switch {
		case want == "" && s != nil:
			t.Errorf("step %d: a line %q, want none", i, s.Said)
		case want != "" && (s == nil || s.Said != want || !s.Loading):
			t.Errorf("step %d: %+v, want %q in progress", i, s, want)
		}
	}

	if got.Counts["generating"] != 2 || got.Counts["asking"] != 1 || got.CountsOfNothing["generating"] != 0 || got.CountsOfNothing["asking"] != 0 {
		t.Errorf("host counts %v, of nothing %v", got.Counts, got.CountsOfNothing)
	}
	if got.Verbs < 45 {
		t.Errorf("the verb table has %d entries", got.Verbs)
	}
}
