// Runs the page's activity wording (web/app/activity.js) under node: the
// tool-name map of each host, a single call's words, a run's sentence, a
// thought's duration, and the live line from what a node reports. Called by
// TestPWAActivityWords with the module's path; prints one JSON object.
// Everything here is made up.

import { pathToFileURL } from "node:url";

const [activityPath] = process.argv.slice(2);
const a = await import(pathToFileURL(activityPath).href);

const kinds = (host, names) => Object.fromEntries(names.map((n) => [n, a.toolKind(host, n)]));
const said = (w) => (w ? (w.details ? `${w.verb}|${w.details}` : w.verb) : null);
const tool = (name, summary, status = "completed") => ({ name, summary, status });
const group = (host, list, loading) => said(a.groupWords(host, list, loading));

const shells = [tool("shell", "go test ./..."), tool("shell", "go vet ./..."), tool("shell", "git diff --stat")];
const mixed = [tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go"), tool("read_file", "/w/c.go"), ...Array.from({ length: 6 }, (_, i) => tool("run_terminal_cmd", `step ${i}`))];

let row = null;
const steps = [];
const hear = (host, heard) => {
  row = a.liveWords(host, row, heard);
  steps.push(row ? { said: said(row), loading: row.loading === true } : null);
};
// an older node: only the flag
hear("codex", { type: "codex", generating: true });
hear("codex", { type: "codex", generating: false });
// a node that reports what runs: the event, then a read's reply, then the end
hear("codex", { type: "activity", activity: { kind: "tool", name: "shell", summary: "Build abc1234 for three platforms; check relay-demo" } });
hear("codex", { generating: true, activity: { kind: "thinking" } });
hear("codex", { generating: true });
hear("codex", { type: "activity", activity: { kind: "working" } });
hear("codex", { type: "activity", activity: null });
hear("codex", { bubbles: [] });
hear("codex", { generating: true, activity: null });

process.stdout.write(
  JSON.stringify({
    cursor: kinds("cursor", ["read_file", "read_file_v2", "Read", "run_terminal_cmd", "run_terminal_command_v2", "Shell", "edit_file", "search_replace", "StrReplace", "Write", "delete_file", "Delete", "grep_search", "Grep", "ripgrep_raw_search", "file_search", "glob_file_search", "Glob", "list_dir", "codebase_search", "web_search", "WebSearch", "WebFetch", "todo_write", "TodoWrite", "read_lints", "task", "Task", "create_plan", "ask_question", "switch_mode", "mcp_synthetic_do", "MCP:synthetic", "synthetic_tool",
      // the rest of the names Cursor 3.23.12's hooks give a tool
      "List", "Fetch", "ReadLints", "WriteShellStdin", "ListMcpResources", "FetchMcpResource", "ComputerUse", "RecordScreen", "Subagent", "mcp_task", "Edit"]),
    codex: kinds("codex", ["shell", "shell_command", "exec_command", "edit", "apply_patch", "web_search", "view_image", "subagent", "update_plan", "write_stdin", "synthetic.lookup", "read_file", "synthetic_tool",
      // the rollout's call names: Codex's own, and the line kinds of the calls that have none
      "local_shell", "spawn_agent", "send_input", "send_message", "followup_task", "wait_agent", "wait", "close_agent", "interrupt_agent", "list_agents", "request_user_input", "image_generation", "tool_search", "mcp__synthetic__lookup", "js_repl"]),
    kiro: kinds("kiro", ["execute_pwsh", "executePwsh", "execute_bash", "str_replace", "strReplace", "fs_write", "fsWrite", "read_file", "readFile", "list_directory", "grep_search", "file_search", "delete_file", "execute", "read", "edit", "delete", "fetch", "search", "synthetic_tool",
      // the rest of Kiro's own tool names
      "runCommand", "controlProcess", "readMultipleFiles", "read_files", "invokeSubAgent", "delegate", "discloseContext", "getDiagnostics", "webSearch", "webFetch", "create_hook"]),
    dsh: kinds("dsh", ["execute", "read", "write", "edit", "ask_user_question", "run_terminal_cmd", "synthetic_tool",
      // DSH NEXT's own tool names
      "bash", "pwsh", "read_image", "str_replace_editor", "glob", "grep", "web_search", "web_fetch", "todo_write", "skill", "subagent", "spawn_teammate", "send_message", "interrupt_agent", "list_agents", "wait_agent", "create_goal", "update_goal", "list_mcp_resources", "read_mcp_resource", "present"]),
    antigravity: kinds("antigravity", ["run_command", "view_file", "task", "plan", "synthetic_tool"]),
    unknownHost: a.toolKind("nope", "read_file"),
    words: {
      shellDone: said(a.toolWords("codex", tool("shell", "go test ./..."))),
      shellRunning: said(a.toolWords("cursor", tool("Shell", "Build abc1234 for three platforms; check relay-demo"), true)),
      readPath: said(a.toolWords("cursor", tool("read_file", "C:\\w\\internal\\node\\main.go"))),
      readFull: a.toolWords("cursor", tool("read_file", "C:\\w\\internal\\node\\main.go")).full,
      readPlain: a.toolWords("kiro", tool("read_file", "main.go")).full,
      editPath: said(a.toolWords("cursor", tool("edit_file", "/w/web/app/style.css"))),
      grep: said(a.toolWords("cursor", tool("grep_search", "TODO"))),
      glob: said(a.toolWords("cursor", tool("glob_file_search", "**/*.go"))),
      ls: said(a.toolWords("cursor", tool("list_dir", "/w/internal"))),
      web: said(a.toolWords("codex", tool("web_search", "synthetic query"))),
      todos: said(a.toolWords("cursor", tool("todo_write", ""))),
      task: said(a.toolWords("cursor", tool("task", "synthetic subtask"))),
      failed: a.toolWords("kiro", tool("execute_pwsh", "go test ./...", "failed")),
      failedRead: said(a.toolWords("dsh", tool("read", "/w/a.go", "failed"))),
      errored: said(a.toolWords("cursor", tool("edit_file", "/w/a.go", "error"))),
      unknown: said(a.toolWords("cursor", tool("synthetic_tool", "synthetic/path.go"))),
      unknownBare: said(a.toolWords("dsh", tool("synthetic_tool", ""))),
      unknownRunning: said(a.toolWords("dsh", tool("synthetic_tool", ""), true)),
      mcp: said(a.toolWords("cursor", tool("mcp_synthetic_lookup", "query one"))),
      codexMcp: said(a.toolWords("codex", tool("synthetic.lookup", ""))),
      codexMcpRunning: said(a.toolWords("codex", tool("mcp__synthetic__lookup", "query one"), true)),
      cursorHookMcp: said(a.toolWords("cursor", tool("MCP:browser_navigate", "https://example.invalid"), true)),
      cursorList: said(a.toolWords("cursor", tool("List", "/w/internal"), true)),
      // a Shell row of Cursor's history whose summary is now the call's description, as Cursor says it after "Ran"
      describedShell: said(a.toolWords("cursor", tool("run_terminal_command_v2", "Lists files in current directory"))),
      shellWrap: said(a.toolWords("codex", tool("shell", "/bin/zsh -lc rg --files"))),
      shellWrapQuoted: said(a.toolWords("codex", tool("shell", "/bin/bash -lc 'go test ./...'"))),
      shellWrapFull: a.toolWords("codex", tool("shell", "/bin/zsh -lc rg --files")).full,
      dshShellRunning: said(a.toolWords("dsh", tool("pwsh", "Build abc1234 for three platforms; check relay-demo"), true)),
      kiroShellRunning: said(a.toolWords("kiro", tool("executePwsh", "go test ./..."), true)),
      codexAgents: said(a.toolWords("codex", tool("wait_agent", ""), true)),
      terminal: said(a.toolWords("cursor", tool("Read", "C:\\Users\\me\\.cursor\\projects\\p1\\terminals\\3.txt"))),
      transcript: said(a.toolWords("cursor", tool("Read", "/home/me/.cursor/projects/p1/agent-transcripts/abc.jsonl"))),
      toolOutput: said(a.toolWords("cursor", tool("Read", "/home/me/.cursor/projects/p1/agent-tools/abc.txt"))),
      skill: said(a.toolWords("cursor", tool("Read", "/home/me/.cursor/skills/synthetic-skill/SKILL.md"))),
      skillRunning: said(a.toolWords("cursor", tool("Read", "/home/me/.cursor/skills/synthetic-skill/SKILL.md"), true)),
      plainSkillFile: said(a.toolWords("cursor", tool("Read", "/w/docs/SKILL.md"))),
      noName: said(a.toolWords("cursor", { summary: "" })),
    },
    groups: {
      mixed: group("cursor", mixed),
      mixedLoading: group("cursor", mixed, true),
      shells: group("codex", shells),
      shellsLoading: group("codex", shells, true),
      oneShell: group("codex", [tool("shell", "Build abc1234 for three platforms")]),
      oneShellBare: group("codex", [tool("shell", "")]),
      oneFile: group("cursor", [tool("read_file", "/w/main.go"), tool("grep_search", "TODO"), tool("run_terminal_cmd", "go vet")]),
      oneFileOneCommand: group("cursor", [tool("read_file", "/w/main.go"), tool("run_terminal_cmd", "go vet")]),
      twoFiles: group("cursor", [tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go"), tool("grep_search", "x"), tool("grep_search", "y")]),
      oneDirectory: group("cursor", [tool("list_dir", "/w/internal"), tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go")]),
      directories: group("cursor", [tool("list_dir", "/w/a"), tool("list_dir", "/w/b"), tool("read_file", "/w/a.go")]),
      searches: group("cursor", [tool("grep_search", "x"), tool("file_search", "y"), tool("codebase_search", "z")]),
      fetches: group("cursor", [tool("web_fetch", "https://example.invalid/a"), tool("web_fetch", "https://example.invalid/b"), tool("web_search", "q")]),
      lints: group("cursor", [tool("read_lints", ""), tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go")]),
      edited: group("codex", [tool("shell", "go build"), tool("edit", "main.go"), tool("shell", "go test")]),
      editedMany: group("cursor", [tool("read_file", "/w/a.go"), tool("edit_file", "/w/a.go"), tool("edit_file", "/w/b.go"), tool("delete_file", "/w/c.go"), tool("run_terminal_cmd", "go test")]),
      deleted: group("cursor", [tool("delete_file", "/w/a.go"), tool("delete_file", "/w/b.go"), tool("read_file", "/w/c.go")]),
      unresolved: group("cursor", [tool("delete_file", "/w/a.go", "error"), tool("edit_file", "/w/b.go", "error"), tool("delete_file", "/w/c.go", "error")]),
      agents: group("cursor", [tool("task", "one"), tool("task", "two"), tool("read_file", "/w/a.go")]),
      mcpTools: group("cursor", [tool("mcp_synthetic_a", ""), tool("mcp_synthetic_b", ""), tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go")]),
      browser: group("cursor", [tool("mcp_browser_navigate", ""), tool("mcp_browser_click", ""), tool("mcp_browser_snapshot", "")]),
      nothingCounted: group("cursor", [tool("todo_write", ""), tool("synthetic_tool", ""), tool("todo_write", "")]),
      someUncounted: group("cursor", [tool("todo_write", ""), tool("run_terminal_cmd", "go build"), tool("run_terminal_cmd", "go test")]),
      borrowedNames: group("codex", [tool("read_file", "/w/a.go"), tool("read_file", "/w/b.go"), tool("grep", "TODO"), tool("shell", "go build"), tool("edit_file", "/w/main.go"), tool("shell", "go test")]),
      oneNothing: group("cursor", [tool("synthetic_tool", "")]),
      kiro: group("kiro", [tool("read_file", "a.go"), tool("execute_pwsh", "go test"), tool("execute_pwsh", "go vet"), tool("str_replace", "main.go")]),
    },
    durations: [undefined, 0, 1, 499, 500, 1200, 1499, 1500, 3000, 3499, 61000].map((ms) => a.thoughtDuration(ms)),
    tenth: a.thoughtDuration(700, 0),
    thought: [said(a.thoughtWords(3000)), said(a.thoughtWords(200)), said(a.thoughtWords(undefined)), said(a.thoughtWords(0)), said(a.thoughtWords(0, true))],
    activity: {
      tool: a.activityWords("cursor", { kind: "tool", name: "Shell", summary: "Build abc1234 for three platforms; check relay-demo" }),
      read: said(a.activityWords("kiro", { kind: "tool", name: "read_file", summary: "main.go" })),
      unknownTool: said(a.activityWords("dsh", { kind: "tool", name: "synthetic_tool", summary: "" })),
      thinking: a.activityWords("codex", { kind: "thinking" }),
      working: a.activityWords("dsh", { kind: "working" }),
      background: a.activityWords("cursor", { kind: "background" }),
      unknownKind: said(a.activityWords("codex", { kind: "something-new" })),
      toolWithoutName: said(a.activityWords("codex", { kind: "tool" })),
      none: a.activityWords("codex", null),
      notAnObject: a.activityWords("codex", "tool"),
    },
    steps,
    counts: a.hostCounts([{ generating: true }, { status: "generating" }, { asking: true, generating: true }, { status: "completed" }, null]),
    countsOfNothing: a.hostCounts(undefined),
    verbs: Object.keys(a.VERBS).length,
    filler: a.FILLER,
  }),
);
