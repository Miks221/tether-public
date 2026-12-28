// What an agent is doing, said the way Cursor's own window says it: a verb
// and the details after it ("已运行 go test ./...", "已查看 3 个文件，运行 6
// 条命令", "思考了 3 秒"), and while it is in progress the verb in progress
// ("正在运行 …", "思考中", "正在规划下一步"). The cases are Cursor 3.23.12's,
// read from its bundle, said in Chinese; the words live in the tables here
// and nowhere else. Tool names and summaries stay as the node sent them. One renderer, activityRow, makes every such
// line of the page: a tool call, the header of a run of them, a thought, the
// live line at the end of a thread, and what a list row says it is doing.
// Node data only ever goes in as text.

import { el, uiIcon } from "./dom.js";

// VERBS is Cursor's dictionary: for each of its tool cases the verb while
// the call runs, once it finished, and when it failed (the bare imperative).
export const VERBS = {
  adopt: ["正在接管代理", "已接管代理", "接管代理"],
  shell: ["正在运行", "已运行", "运行"],
  delete: ["正在删除", "已删除", "删除"],
  glob: ["正在搜索文件", "已搜索文件", "搜索文件"],
  grep: ["正在查找", "已查找", "查找"],
  read: ["正在读取", "已读取", "读取"],
  updateTodos: ["正在更新待办", "已更新待办", "更新待办"],
  readTodos: ["正在读取待办", "已读取待办", "读取待办"],
  edit: ["正在编辑", "已编辑", "编辑"],
  create: ["正在创建", "已创建", "创建"], // an edit that makes a new file
  ls: ["正在列出", "已列出", "列出"],
  readLints: ["正在读取诊断", "已读取诊断", "读取诊断"],
  mcp: ["正在运行", "已运行", "运行"],
  getMcpTools: ["正在查找工具", "已查找工具", "查找工具"],
  semSearch: ["正在搜索", "已搜索", "搜索"],
  createPlan: ["正在写计划", "已写计划", "写计划"],
  webSearch: ["正在搜索网页", "已搜索网页", "搜索网页"],
  task: ["正在处理任务", "已完成任务", "处理任务"],
  getAgentStatus: ["正在查看代理", "已查看代理", "查看代理"],
  sendToAgent: ["正在给代理发消息", "已给代理发消息", "给代理发消息"],
  readAgentTranscript: ["正在读取记录", "已读取记录", "读取记录"],
  createAgent: ["正在创建代理", "已创建代理", "创建代理"],
  stopAgent: ["正在停止代理", "已停止代理", "停止代理"],
  listMcpResources: ["正在列出资源", "已列出资源", "列出资源"],
  readMcpResource: ["正在读取资源", "已读取资源", "读取资源"],
  applyAgentDiff: ["正在应用改动", "已应用改动", "应用改动"],
  askQuestion: ["正在提问", "已提问", "提问"],
  blameByFilePath: ["正在查看提交记录", "已查看提交记录", "查看提交记录"],
  await: ["正在等待", "已等待", "等待"],
  fetch: ["正在抓取", "已抓取", "抓取"],
  switchMode: ["正在切换模式", "已切换模式", "切换模式"],
  generateImage: ["正在生成图片", "已生成图片", "生成图片"],
  generateVideo: ["正在生成视频", "已生成视频", "生成视频"],
  recordScreen: ["正在录屏", "已录屏", "录屏"],
  computerUse: ["正在操作电脑", "已操作电脑", "操作电脑"],
  writeShellStdin: ["正在写入终端", "已写入终端", "写入终端"],
  reflect: ["正在回顾", "已回顾", "回顾"],
  setupVmEnvironment: ["正在准备虚拟机", "已准备虚拟机", "准备虚拟机"],
  replaceEnv: ["正在替换环境", "已替换环境", "替换环境"],
  searchConversations: ["正在搜索对话", "已搜索对话", "搜索对话"],
  createGoal: ["正在创建目标", "已创建目标", "创建目标"],
  updateGoal: ["正在更新目标", "已更新目标", "更新目标"],
  truncated: ["正在处理", "已处理", "处理"],
  webFetch: ["正在抓取网页", "已抓取网页", "抓取网页"],
  writeCanvas: ["正在写画布", "已写画布", "写画布"],
  readCanvas: ["正在读取画布", "已读取画布", "读取画布"],
  write: ["正在写入", "已写入", "写入"],
  // a read of a skill's own file is that skill being used
  skill: ["正在使用", "已使用", "使用"],
};

// What Cursor says where no tool is named.
export const THINKING = "思考中";
export const THOUGHT = "思考了";
export const FILLER = "正在规划下一步"; // working, with nothing more specific known
export const BACKGROUND = "这一轮已结束，后台子任务还在跑";
export const ATTEMPTED = "没成功"; // the details of a call that failed
export const SKIPPED_QUESTIONS = "跳过了问题"; // a skipped ask_question form in the thread
const GROUP = { explore: ["正在查看", "已查看"], run: ["正在运行", "已运行"], image: ["正在生成", "已生成"], unresolved: ["正在删除", "删除"] };

// TOOL_NAMES maps each host's own tool names to Cursor's cases. Cursor's
// are its history's (toolFormerData.name: read_file, run_terminal_cmd, …,
// with their _v2 forms), its agent tools' and those its 3.23.12 hooks name
// (Shell, Read, Write, Delete, List, Grep, Fetch, …; the task tool is Task,
// Subagent or mcp_task by model); Codex's are what the node's rollout reader
// names its items (shell, edit, web_search, view_image, subagent) and the
// rollout's own call names (exec_command, apply_patch, spawn_agent, …);
// Kiro's are its tool names in both spellings (execute_pwsh, executePwsh)
// and, where a call has none, its kind (execute, read, edit, delete, fetch,
// search); DSH's are its harness's (bash, pwsh, read, …); Antigravity's are
// the node's names for its step kinds (run_command, view_file, …; a GENERIC
// step is task or plan). Names are matched
// without case and punctuation. A name that is in no table is said as
// "Ran <name>".
const NAMES = {
  cursor: {
    shell: "run_terminal_cmd run_terminal_command run_terminal_command_v2 Shell terminal",
    read: "read_file read_file_v2 Read",
    edit: "edit_file edit_file_v2 search_replace StrReplace Edit Write MultiEdit multi_edit apply_patch ApplyPatch reapply edit_notebook EditNotebook",
    delete: "delete_file Delete",
    glob: "file_search glob_file_search Glob",
    grep: "grep_search grep ripgrep_search ripgrep_raw_search Grep",
    ls: "list_dir list_dir_v2 LS List",
    semSearch: "codebase_search semantic_search_full SemanticSearch search_symbols deep_search",
    webSearch: "web_search WebSearch",
    webFetch: "web_fetch WebFetch",
    fetch: "fetch Fetch fetch_pull_request",
    updateTodos: "todo_write TodoWrite",
    readTodos: "todo_read TodoRead",
    readLints: "read_lints ReadLints",
    task: "task task_v2 Task Subagent mcp_task",
    createPlan: "create_plan CreatePlan",
    askQuestion: "ask_question AskQuestion",
    switchMode: "switch_mode SwitchMode",
    generateImage: "generate_image GenerateImage",
    generateVideo: "generate_video GenerateVideo",
    createGoal: "CreateGoal",
    updateGoal: "UpdateGoal",
    getMcpTools: "GetMcpTools",
    getAgentStatus: "GetAgentStatus",
    sendToAgent: "SendToAgent",
    readAgentTranscript: "ReadAgentTranscript",
    createAgent: "CreateAgent",
    stopAgent: "StopAgent",
    await: "await Await await_task AwaitShell",
    writeShellStdin: "write_shell_stdin WriteShellStdin",
    listMcpResources: "list_mcp_resources ListMcpResources",
    readMcpResource: "read_mcp_resource ReadMcpResource FetchMcpResource",
    mcp: "mcp call_mcp_tool CallMcpTool",
    computerUse: "computer_use ComputerUse",
    recordScreen: "record_screen RecordScreen",
    applyAgentDiff: "apply_agent_diff",
    reflect: "reflect",
  },
  claude: {
    shell: "Bash PowerShell",
    read: "Read",
    edit: "Edit Write NotebookEdit",
    glob: "Glob",
    grep: "Grep",
    webSearch: "WebSearch",
    task: "Agent Task",
    askQuestion: "AskUserQuestion",
    updateTodos: "TodoWrite TaskCreate TaskUpdate",
  },
  codex: {
    shell: "shell shell_command exec_command local_shell container.exec unified_exec",
    edit: "edit apply_patch",
    webSearch: "web_search web_search_call",
    read: "view_image",
    task: "subagent spawn_agent",
    sendToAgent: "send_input send_message followup_task",
    await: "wait_agent wait",
    stopAgent: "close_agent interrupt_agent",
    getAgentStatus: "list_agents",
    askQuestion: "request_user_input",
    generateImage: "image_generation",
    getMcpTools: "tool_search",
    updateTodos: "update_plan",
    writeShellStdin: "write_stdin",
    listMcpResources: "list_mcp_resources list_mcp_resource_templates",
    readMcpResource: "read_mcp_resource",
  },
  kiro: {
    shell: "execute execute_pwsh execute_bash executePwsh executeBash run_command control_pwsh_process control_bash_process control_process",
    read: "read read_file read_files read_multiple_files read_code",
    edit: "edit fs_write fs_append str_replace edit_code semantic_rename smart_relocate move",
    delete: "delete delete_file",
    ls: "list_directory",
    glob: "file_search",
    grep: "grep_search",
    semSearch: "search",
    fetch: "fetch",
    webSearch: "remote_web_search web_search",
    webFetch: "web_fetch",
    readLints: "get_diagnostics",
    task: "invoke_sub_agent delegate",
    skill: "disclose_context",
    askQuestion: "user_input",
    updateTodos: "task_status",
  },
  antigravity: {
    shell: "run_command command_status",
    read: "view_file",
    grep: "grep_search",
    edit: "code_action file_change",
    webSearch: "search_web",
    webFetch: "read_url_content",
    ls: "list_directory",
    glob: "find",
    mcp: "mcp_tool",
    task: "task",
    updateTodos: "plan",
  },
  dsh: {
    shell: "execute bash pwsh shell",
    read: "read read_file read_image",
    edit: "edit write write_file edit_file str_replace_editor",
    delete: "delete delete_file",
    glob: "glob",
    grep: "grep",
    ls: "ls list",
    fetch: "fetch",
    webSearch: "web_search",
    webFetch: "web_fetch",
    task: "task subagent",
    createAgent: "spawn_teammate",
    sendToAgent: "send_message",
    await: "wait_agent",
    stopAgent: "interrupt_agent",
    getAgentStatus: "list_agents",
    skill: "skill",
    createGoal: "create_goal",
    updateGoal: "update_goal",
    updateTodos: "todo_write",
    askQuestion: "ask_user_question",
    listMcpResources: "list_mcp_resources list_mcp_resource_templates",
    readMcpResource: "read_mcp_resource",
  },
};
const norm = (name) => String(name || "").toLowerCase().replace(/[^a-z0-9]/g, "");
export const TOOL_NAMES = Object.fromEntries(Object.entries(NAMES).map(([host, kinds]) => [host, Object.fromEntries(Object.entries(kinds).flatMap(([kind, names]) => names.split(" ").map((n) => [norm(n), kind])))]));
// A name a host's own table lacks is taken from the others' where they all
// mean the same by it (read_file is a read whoever says it); a name they
// disagree on is not guessed.
const SHARED = (() => {
  const seen = new Map();
  for (const table of Object.values(TOOL_NAMES)) for (const [name, kind] of Object.entries(table)) seen.set(name, seen.has(name) && seen.get(name) !== kind ? null : kind);
  return Object.fromEntries([...seen].filter(([, kind]) => kind));
})();

// toolKind is Cursor's case for a host's tool name, or null for a name no
// table has. A tool of an MCP server (mcp_…, MCP:…, Codex's mcp__server__tool
// and server.tool) is Cursor's mcp case whatever it is called.
export function toolKind(host, name) {
  const raw = String(name || "");
  const table = TOOL_NAMES[host] || TOOL_NAMES.cursor;
  const key = norm(raw);
  if (key && Object.hasOwn(table, key)) return table[key];
  if (/^mcp[_:.-]/i.test(raw) || (host === "codex" && /^[^.\s]+\.[^.\s]/.test(raw))) return "mcp";
  if (key && Object.hasOwn(SHARED, key)) return SHARED[key];
  return null;
}

// baseName is the last part of a path, as Cursor shows a file.
function baseName(path) {
  const parts = String(path).split(/[/\\]/).filter(Boolean);
  return parts[parts.length - 1] || String(path);
}

// specialRead is Cursor's wording for a read of one of its own files: a
// terminal's, an agent transcript, a tool's saved output, a skill.
const SKILL_ROOTS = [".cursor/skills/", ".cursor/skills-cursor/", ".cursor/cloud-skills/", ".cursor/plugins/", ".claude/skills/", ".claude/plugins/", ".codex/skills/", ".grok/skills/", ".agents/skills/"];
function specialRead(path) {
  const parts = String(path).split(/[/\\]/).filter(Boolean);
  const flat = String(path).replace(/\\/g, "/");
  if ((flat.endsWith("/SKILL.md") || flat === "SKILL.md") && SKILL_ROOTS.some((r) => flat.includes(r)) && parts.length >= 2) return { verbs: VERBS.skill, details: parts[parts.length - 2] };
  for (let i = 0; i < parts.length - 3; i++) {
    if (parts[i] !== ".cursor" || parts[i + 1] !== "projects") continue;
    const rest = parts.slice(i + 4);
    if (parts[i + 3] === "terminals" && rest.length === 1 && /^(ext-)?\d+\.txt$/.test(rest[0])) return { verbs: VERBS.read, details: "终端输出" };
    if (parts[i + 3] === "agent-transcripts") return { verbs: VERBS.read, details: "代理记录" };
    if (parts[i + 3] === "agent-tools" && rest.length === 1 && rest[0].endsWith(".txt")) return { verbs: VERBS.read, details: "工具输出" };
  }
  return null;
}

const FAILED = new Set(["failed", "error", "errored"]);
const FILE_KINDS = new Set(["edit", "delete", "ls", "write"]);
const SHELL_WRAP = /^(?:\/(?:usr\/)?bin\/)?(?:ba|z)?sh(?:\s+-[lc]+)+\s+/i;

// stripShellWrapper drops a leading `/bin/zsh -lc` (and the same family) from
// what the row shows; the opened row and the tooltip keep the original.
function stripShellWrapper(s) {
  let t = String(s ?? "").trim();
  const m = t.match(SHELL_WRAP);
  if (!m) return t;
  t = t.slice(m[0].length).trim();
  if (t.length >= 2) {
    const q = t[0];
    if ((q === "'" || q === '"') && t[t.length - 1] === q) t = t.slice(1, -1);
  }
  return t || String(s).trim();
}

// toolWords says one tool call: the verb by Cursor's case and by whether it
// runs, finished or failed, and the details the node's summary gives (a
// file by its name, as Cursor shows it; a command, a description or a query
// as they are). A failed call is Cursor's bare imperative and "attempted".
// full is the whole summary, for the opened row and the tooltip.
export function toolWords(host, tool, loading = false) {
  const name = String(tool?.name || "工具");
  const full = String(tool?.summary || "");
  const kind = toolKind(host, name);
  const failed = !loading && FAILED.has(String(tool?.status || "").toLowerCase());
  let verbs = VERBS[kind] || VERBS.shell;
  let details = full;
  if (!kind) details = full && full !== name ? `${name} ${full}` : name;
  else if (kind === "mcp") {
    // Codex's rollout names a call mcp__server__tool, its history server.tool: both read as server.tool
    const called = /^mcp__/i.test(name) ? name.slice(5).replace(/__/g, ".") : name.replace(/^mcp[_:.-]\s*/i, "");
    details = full ? `${called} ${full}` : called;
  } else if (kind === "read") {
    const special = host === "cursor" && full ? specialRead(full) : null;
    if (special) ({ verbs, details } = special);
    else details = full ? baseName(full) : "";
  } else if (FILE_KINDS.has(kind)) details = full ? baseName(full) : "";
  if (kind === "shell" && details) details = stripShellWrapper(details);
  const shown = failed ? ATTEMPTED : details;
  return { verb: verbs[loading ? 0 : failed ? 2 : 1], details: shown, full: failed || full !== details ? full : "", kind, failed, name: details };
}

const count = (n, unit) => `${n} ${unit}`;

// groupWords says a run of tool calls in one line, by Cursor's rules for a
// group of steps: all commands are "Ran 6 commands" (one alone is its own
// description); all images "Generated 2 images"; a run that changed files
// leads with them ("Edited main.go, explored 3 files, ran 1 command"); any
// other is "Explored" and its parts: directories, files, searches,
// fetches, lints, tools, browser actions, images, "ran n commands", agents.
// A single file or directory that leads the line is named. Cursor counts
// an MCP call as a tool; the page folds calls Cursor never groups (a todo
// update, a tool no table has), and counts each of those as a tool too, so
// the line accounts for every call. A run of nothing but those is Cursor's
// fallback, "Ran n tools". While a group runs Cursor shows its verb alone.
export function groupWords(host, tools, loading = false) {
  const n = tools.length;
  const s = { files: [], directories: [], searches: 0, fetches: 0, lints: 0, commands: 0, mcp: 0, other: 0, browser: 0, tasks: 0, images: 0, edits: 0, deletes: 0, changed: [], changes: 0 };
  let description = "";
  for (const t of tools) {
    const w = toolWords(host, t);
    switch (w.kind) {
      case "read":
        if (w.name) s.files.push(w.name);
        break;
      case "ls":
        if (w.name) s.directories.push(w.name);
        break;
      case "glob": case "grep": case "semSearch": case "searchConversations": case "webSearch": case "getMcpTools":
        s.searches += 1;
        break;
      case "fetch": case "webFetch":
        s.fetches += 1;
        break;
      case "readLints":
        s.lints += 1;
        break;
      case "shell":
        s.commands += 1;
        description = stripShellWrapper(String(t?.summary || ""));
        break;
      case "mcp":
        if (/(^|[_:.-])browser_/i.test(String(t?.name || ""))) s.browser += 1;
        else s.mcp += 1;
        break;
      case "task":
        s.tasks += 1;
        break;
      case "generateImage":
        s.images += 1;
        break;
      case "edit": case "write": case "delete":
        s.changes += 1;
        if (w.failed) break;
        if (w.kind === "delete") s.deletes += 1;
        else s.edits += 1;
        if (w.name) s.changed.push(w.name);
        break;
      default:
        s.other += 1;
    }
  }
  const said = (verbs, details) => ({ verb: verbs[loading ? 0 : 1], details: loading ? "" : details || "" });
  if (n > 0 && s.other === n) return said(GROUP.run, count(n, "个工具"));
  if (s.browser > 0 && s.browser === n) return said(GROUP.run, count(n, "次浏览器操作"));
  if (s.commands > 0 && s.commands === n) return said(GROUP.run, n === 1 ? description || "命令" : count(n, "条命令"));
  if (s.images > 0 && s.images === n) return said(GROUP.image, count(n, "张图片"));
  const change = s.edits > 0 ? { verbs: VERBS.edit, files: s.edits + s.deletes } : s.deletes > 0 ? { verbs: VERBS.delete, files: s.deletes } : null;
  if (!change && n > 0 && s.changes === n) return said(GROUP.unresolved, ATTEMPTED);
  const parts = [];
  if (change) parts.push(s.changed.length === 1 && change.files === 1 ? s.changed[0] : count(change.files, "个文件"));
  const explored = [];
  const leads = parts.length === 0;
  if (s.directories.length) explored.push(leads && s.directories.length === 1 ? s.directories[0] : count(s.directories.length, "个目录"));
  if (s.files.length) explored.push(leads && explored.length === 0 && s.files.length === 1 ? s.files[0] : count(s.files.length, "个文件"));
  if (s.searches) explored.push(count(s.searches, "次搜索"));
  if (s.fetches) explored.push(count(s.fetches, "次抓取"));
  if (s.lints) explored.push("代码诊断");
  if (s.mcp + s.other) explored.push(count(s.mcp + s.other, "个工具"));
  if (s.browser) explored.push(count(s.browser, "次浏览器操作"));
  if (change && explored.length) explored[0] = `查看 ${explored[0]}`;
  parts.push(...explored);
  if (s.images) parts.push(count(s.images, "张图片"));
  if (s.commands) parts.push(`运行 ${count(s.commands, "条命令")}`);
  if (s.tasks) parts.push(count(s.tasks, "个子代理"));
  if (parts.length === 0) return said(GROUP.run, count(n, "个工具"));
  return said(change ? change.verbs : GROUP.explore, parts.join("，"));
}

// thoughtDuration is how long a thought took, as Cursor writes it next to
// "Thought": under half a second "briefly", then whole seconds ("3s"); a
// duration that rounds to no second is given to a tenth ("0.4s" never shows:
// it is "briefly"; seconds may be given apart from the milliseconds, as
// Cursor's own callers do).
export function thoughtDuration(ms, seconds = ms > 0 ? Math.round(ms / 1000) : 0) {
  if (ms !== undefined && ms > 0 && ms < 500) return "片刻";
  if (ms !== undefined && ms > 0 && seconds === 0) return `${(ms / 1000).toFixed(1)} 秒`;
  return seconds > 0 ? `${seconds} 秒` : "片刻";
}

// thoughtWords says a thought: "Thinking" while it goes on, then "Thought"
// and how long it took where the page knows that, "Thought" alone where not.
export function thoughtWords(ms, loading = false) {
  if (loading) return { verb: THINKING, details: "", loading: true };
  return { verb: THOUGHT, details: typeof ms === "number" && ms > 0 ? thoughtDuration(ms) : "" };
}

// Conversation events share an id namespace across hosts. These phases
// belong to a Molten stream only, not a same-id thread in another host.
export function acceptsActivity(host, source, activity) {
  return (activity?.kind !== "replying" && activity?.kind !== "summarizing") || (host === "cursor" && source === "molten");
}

// activityWords says what a node reports a conversation is doing now:
// {kind: "tool", name, summary} is that tool's verb in progress and its
// details, {kind: "thinking"} is "Thinking", {kind: "background"} (the turn
// ended, subagents it started still run) says so, and {kind: "working"},
// like any kind this page does not know, is a fallback. A Molten desktop
// turn can be running without a live stream: a checkpoint of finished
// steps cannot say the model is planning. null means no line.
export function activityWords(host, activity, source = "") {
  if (!activity || typeof activity !== "object" || !acceptsActivity(host, source, activity)) return null;
  if (activity.kind === "tool" && typeof activity.name === "string" && activity.name) {
    // Molten supplies the wait target and an optional upper bound. This is
    // not a deadline: an elapsed timeout is not a completion event.
    if (host === "cursor" && activity.name === "Await" && typeof activity.summary === "string") {
      const wait = /^(shell|agent|task)(?: \(up to ([1-9]\d{0,6})s\))?$/.exec(activity.summary);
      if (wait) {
        const target = { shell: "终端返回", agent: "子任务完成", task: "任务完成" }[wait[1]];
        return { verb: `正在等待${target}`, details: wait[2] ? `最长 ${wait[2]} 秒` : "", loading: true };
      }
    }
    const w = toolWords(host, { name: activity.name, summary: typeof activity.summary === "string" ? activity.summary : "" }, true);
    return { verb: w.verb, details: w.details, full: w.full, loading: true };
  }
  if (activity.kind === "thinking") return { verb: THINKING, details: "", loading: true };
  if (activity.kind === "background") return { verb: BACKGROUND, details: "", loading: true };
  if (activity.kind === "replying" || activity.kind === "summarizing") {
    return { kind: activity.kind, verb: activity.kind === "replying" ? "正在回复" : "正在整理上下文", details: "", loading: true };
  }
  return { fallback: true, verb: host === "cursor" && source === "molten" ? "处理中" : FILLER, details: "", loading: true };
}

// liveWords is the live line after one more thing was heard about a turn:
// row is the line so far (null: none), heard is an event's data or a read's
// reply. The node's activity, when it is there (null included), is the last
// word: it says more than the flag and comes with it. Without it the
// generating flag stands in: true keeps a line that says more and otherwise
// shows the filler, false ends the line.
export function liveWords(host, row, heard, source = "") {
  if (!heard || typeof heard !== "object") return row;
  if (heard.generating === false) row = null;
  // The first read may identify Molten after a generic line was painted.
  if (heard.generating === true && (!row || row.fallback || !acceptsActivity(host, source, row))) {
    row = activityWords(host, { kind: "working" }, source);
  }
  if (Object.hasOwn(heard, "activity") && acceptsActivity(host, source, heard.activity)) row = activityWords(host, heard.activity, source);
  return row;
}

// --- the row ---------------------------------------------------------------

// activityRow makes a line: the verb, the details after it, and with
// chevron the mark of a line that opens. words is {verb, details, loading}
// and, for a tool call, full: the whole summary, which the line shows once
// opened. Only a line in progress carries data-loading (its verb shimmers).
export function activityRow(words, { tag = "div", cls = "", chevron = false, attrs = {} } = {}) {
  const row = el(tag, { class: cls ? `activity ${cls}` : "activity", ...attrs }, el("span", { class: "activity-verb" }), el("span", { class: "activity-details" }), el("span", { class: "activity-full" }), chevron ? uiIcon("chevron") : null);
  paintActivity(row, words);
  return row;
}

// paintActivity writes words into a row made by activityRow, in place: the
// element and its verb stay, so a shimmer under way does not start again.
export function paintActivity(row, words) {
  const part = (cls) => row.querySelector(`:scope > .activity-${cls}`);
  const set = (node, text) => {
    if (node.textContent !== text) node.textContent = text;
    node.hidden = !text;
  };
  set(part("verb"), words.verb || "");
  set(part("details"), words.details || "");
  set(part("full"), words.full || "");
  row.toggleAttribute("data-loading", !!words.loading);
  row.toggleAttribute("data-failed", !!words.failed);
  if (words.full) row.title = words.full;
  else row.removeAttribute("title");
}

// Which running mark a host draws. Cursor's dot grid is the default, and the
// one a host uses when its own app has no loader of its own. Molten is
// Cursor's agents window, so it draws the same grid.
const MARK_SHAPE = {
  cursor: "cursor",
  "cursor-molten": "cursor",
  codex: "codex",
  kiro: "kiro",
  dsh: "dsh",
  antigravity: "cursor",
  claude: "cursor",
};

function markShape(host) {
  return MARK_SHAPE[host] || "cursor";
}

// DSH's ongoing StateDot: a 24-unit ring, track under a short arc. The mark
// turns the whole glyph; the arc's dash breathes on its own (style.css).
function dshMark() {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "dsh-spin");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  for (const cls of ["dsh-track", "dsh-arc"]) {
    const circle = document.createElementNS(ns, "circle");
    circle.setAttribute("class", cls);
    circle.setAttribute("cx", "12");
    circle.setAttribute("cy", "12");
    circle.setAttribute("r", "9.5");
    svg.append(circle);
  }
  return svg;
}

// workMark is the mark before a list row's title while that conversation
// works. No host: the paging spinner on older messages, which is not a
// conversation. A host: that host's own loader (data-indicator), Cursor's
// when the host has none. It carries data-live, like every element that
// claims "now". A host capsule does not use it.
export function workMark(host) {
  if (!host) return el("span", { class: "work-mark", "data-live": "", "aria-hidden": "true" });
  const shape = markShape(host);
  const mark = el("span", {
    class: "work-mark",
    "data-live": "",
    "data-host": host,
    "data-indicator": shape,
    "aria-hidden": "true",
  });
  if (shape === "cursor") mark.append(workDots());
  else if (shape === "dsh") mark.append(dshMark());
  return mark;
}

const DOT_LABELS = { unread: "未读", ask: "等你回答", error: "出错" };

// listDot is Cursor's 6px status circle before a list row that is not
// running: unread (accent), waiting for the person (yellow), or error (red).
export function listDot(kind) {
  const label = DOT_LABELS[kind] || "";
  return el("span", { class: "list-dot", "data-kind": kind || undefined, "aria-hidden": label ? undefined : "true" },
    el("span", { class: "list-dot-face", "aria-hidden": "true" }),
    label ? el("span", { class: "visually-hidden" }, label) : null);
}

// workDots is the mark of Cursor's Working chip: Cursor's dot-grid loader
// (sine_3x3, style.css), drawn the way Cursor draws it: nine dots of radius
// 1.125 four apart in a 10.5 box. Every copy starts at the same point of a
// clock shared by the page, as Cursor syncs its loaders, so a redrawn chip
// does not jump back to the first frame.
const WORK_DOTS_MS = 1400;
export function workDots() {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "work-dots");
  svg.setAttribute("viewBox", "0 0 10.5 10.5");
  svg.setAttribute("data-live", "");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  svg.style.setProperty("--work-dots-delay", `${-Math.round(performance.now() % WORK_DOTS_MS)}ms`);
  for (let i = 0; i < 9; i++) {
    const dot = document.createElementNS(ns, "circle");
    dot.setAttribute("cx", String(1.25 + (i % 3) * 4));
    dot.setAttribute("cy", String(1.25 + Math.floor(i / 3) * 4));
    dot.setAttribute("r", "1.125");
    svg.append(dot);
  }
  return svg;
}

// How far back 最近 looks, on this device. Eight hours until the owner picks
// another of these.
const RECENT_KEY = "tether.ui.recentHours";
export const RECENT_CHOICES = [1, 4, 8, 24, 72];

export function recentHours() {
  let n = 8;
  try { n = Number(localStorage.getItem(RECENT_KEY)); } catch { n = 8; }
  return RECENT_CHOICES.includes(n) ? n : 8;
}

export function setRecentHours(n) {
  if (!RECENT_CHOICES.includes(n)) return recentHours();
  try { localStorage.setItem(RECENT_KEY, String(n)); } catch { /* This page still uses the choice. */ }
  return n;
}

export function nextRecentHours() {
  const i = RECENT_CHOICES.indexOf(recentHours());
  return setRecentHours(RECENT_CHOICES[(i + 1) % RECENT_CHOICES.length]);
}

// A finished conversation the owner has not opened since it last changed.
// Opening it clears the number; a later change brings it back. One that is
// still waiting for an answer is counted apart from this, until it is answered.
const SEEN_KEY = "tether.ui.seen";

function seenMap() {
  try {
    const v = JSON.parse(localStorage.getItem(SEEN_KEY) || "{}");
    return v && typeof v === "object" ? v : {};
  } catch {
    return {};
  }
}

export function markSeen(host, id, at) {
  if (!host || id === undefined || id === null || id === "") return;
  const m = seenMap();
  m[`${host}\0${id}`] = Number(at) || Date.now();
  const keys = Object.keys(m);
  if (keys.length > 300) {
    keys.sort((a, b) => (Number(m[a]) || 0) - (Number(m[b]) || 0));
    for (const k of keys.slice(0, keys.length - 300)) delete m[k];
  }
  try { localStorage.setItem(SEEN_KEY, JSON.stringify(m)); } catch { /* The number still drops for this page. */ }
}

function seenAt(host, id) {
  return Number(seenMap()[`${host}\0${id}`]) || 0;
}

function unseenDone(c, host, now) {
  if (!c || c.asking === true || c.generating || c.status === "generating") return false;
  if (c.unread === false && c.status !== "error") return false;
  if (c.status !== "completed" && c.status !== "aborted" && c.status !== "error") return false;
  const at = Number(c.updated_at) || 0;
  if (!at || now - at > recentHours() * 3600_000) return false;
  return seenAt(host, c.id) < at;
}

// hostMark is the blue number on a host's capsule: conversations that wait
// for an answer, plus finished ones the owner has not opened since they
// changed. A conversation that is only running adds nothing, and the capsule
// does not spin. counts is {asking, done} or {attention}.
export function hostMark(tab, counts) {
  const asking = Number(counts?.asking) || 0;
  const done = Number(counts?.done) || 0;
  const n = Math.max(0, Number(counts?.attention ?? (asking + done)) || 0);
  let mark = tab.querySelector(":scope > .host-mark");
  if (n <= 0) {
    mark?.remove();
    return;
  }
  const text = n > 99 ? "99+" : String(n);
  if (!mark || mark.dataset.kind !== "count") {
    mark?.remove();
    mark = el("span", { class: "host-mark count-mark", "data-kind": "count" });
    tab.append(mark);
  }
  if (mark.textContent !== text) mark.textContent = text;
  const label = `${text} 件待看`;
  if (mark.getAttribute("aria-label") !== label) {
    mark.setAttribute("role", "img");
    mark.setAttribute("aria-label", label);
  }
}

// hostCounts counts, in a host's list rows, the conversations that work,
// the ones that wait for an answer, and the finished ones not opened since
// they changed (done). The capsule adds asking and done.
export function hostCounts(rows, host = "") {
  let generating = 0, asking = 0, done = 0;
  const now = Date.now();
  for (const c of Array.isArray(rows) ? rows : []) {
    if (c?.asking === true) asking += 1;
    else if (c?.generating || c?.status === "generating") generating += 1;
    if (unseenDone(c, host, now)) done += 1;
  }
  return { generating, asking, done };
}
