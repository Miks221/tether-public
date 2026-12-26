package molten

import (
	_ "embed"
	"strings"
	"sync"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
)

//go:embed testdata/agenthost-methods-3.32.25.txt
var methodTableSrc string

var (
	tableOnce   sync.Once
	serviceName string
	methodNames []string
)

func loadMethodTable() {
	tableOnce.Do(func() {
		serviceName, methodNames = parseMethodTable(methodTableSrc)
	})
}

func parseMethodTable(src string) (string, []string) {
	lines := strings.Split(src, "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "# ") {
		panic("molten spec: method table has no header")
	}
	service, _, ok := strings.Cut(strings.TrimPrefix(lines[0], "# "), ",")
	if !ok || service == "" {
		panic("molten spec: method table header has no service")
	}
	var methods []string
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		methods = append(methods, line)
	}
	if len(methods) != 64 {
		panic("molten spec: method table does not have 64 methods")
	}
	return service, methods
}

func profile() rpc.Profile {
	loadMethodTable()
	return rpc.Profile{
		Service: serviceName,
		Methods: map[rpc.Method]string{
			rpc.GetDaemonInfo():            "GetDaemonInfo",
			rpc.ListSessions():             "ListSessions",
			rpc.SendMessage():              "SendMessage",
			rpc.InterruptTurn():            "InterruptTurn",
			rpc.CancelQueuedTurn():         "CancelQueuedTurn",
			rpc.WatchSessionInteractions(): "WatchSessionInteractions",
			rpc.RespondToInteraction():     "RespondToInteraction",
			rpc.CreateSession():            "CreateSession",
			rpc.ListModels():               "ListModels",
			rpc.SendAction():               "SendAction",
			rpc.PushPermissions():          "PushAgentHostSessionPermissions",
			rpc.SetSessionTitle():          "SetSessionTitle",
			rpc.AttachSession():            "AttachSession",
		},
		Table:      append([]string(nil), methodNames...),
		Socket:     "daemon.sock",
		InfoFile:   "daemon.json",
		PIDFile:    "molten-daemon.pid",
		PipePrefix: "grok-build-desktop",
		Info:       rpc.InfoFields{PID: "pid", Start: "startTime", Version: "cursorVersion"},
		Handshake: rpc.Handshake{
			RevisionField:  "expectedApiSchemaRevision",
			LocalLoopField: "desiredLocalLoopEnabled",
			Revision:       "1",
			LocalLoop:      true,
			RespRevision:   "apiSchemaRevision",
			RespPID:        "processPid",
			RespLocalLoop:  "localLoopEnabled",
		},
		Interrupt: rpc.InterruptFields{
			Session: "sessionId", Turn: "turnId", InitiatedBy: "initiatedBy", UserStop: "USER_STOP",
		},
		Action: rpc.ActionFields{
			Session: "sessionId", Action: "action", User: "userMessageAction", Message: "userMessage",
			Text: "text", MessageID: "messageId", Delivery: "delivery",
			Now: "AGENT_HOST_SEND_DELIVERY_NOW", Steered: "AGENT_HOST_SEND_DELIVERY_STEERED",
			Replace:   "replaceQueuedTurnId",
			Requested: "requestedModel",
			Options:   "turnOptions", OmitFiles: "omitRequestContextFileContents", HostHooks: "hostFiresTurnHooks",
		},
		Permit: rpc.PermitFields{
			Session: "sessionId", Client: "clientInstanceId", Permissions: "permissions",
			Allow: "allow", Deny: "deny", Approval: "approvalMode", ReadBoundary: "readBoundary",
			UserPolicy: "userConfiguredPolicy", PolicyType: "type", TeamPolicy: "teamAdminPolicy",
			Network: "networkPolicy", NetDefault: "defaultAction", ExtraReads: "additionalReadPaths",
			OverrideReads: "allowUserOverrideReadPaths",
			Ask:           "AGENT_EXEC_APPROVAL_MODE_ASK_EVERY_TIME", Unrestricted: "AGENT_EXEC_APPROVAL_MODE_UNRESTRICTED",
			InsecureNone: "TYPE_INSECURE_NONE", WorkspaceReadWrite: "TYPE_WORKSPACE_READWRITE",
			BoundaryWorkspace: "AGENT_READ_BOUNDARY_WORKSPACE", TeamBoundary: "READ_BOUNDARY_MODE_WORKSPACE",
			NetDeny:  "DEFAULT_ACTION_DENY",
			NoneTool: "Mcp(molten-glass-none:none)",
			ComputerDeny: []string{
				"Mcp(cursor-computer-use:*)",
				"Mcp(computer-use:*)",
				"Mcp(Computer Use:*)",
			},
			PendingAllow: "molten-glass-admin-pending.invalid",
			Accepted:     "accepted",
		},
		Title: rpc.TitleFields{Session: "sessionId", Title: "title"},
		Attach: rpc.AttachFields{
			Session: "sessionId", Update: "interactionUpdate", Delta: "textDelta",
			Text: "text", Ended: "turnEnded", Settled: "turnSettled",
			Tool: "toolCallStarted", Partial: "partialToolCall",
			Event: "eventId", Cursor: "lastEventId", Started: "turnStarted",
			Progress: rpc.ProgressFields{
				Completed: "toolCallCompleted", Thinking: "thinkingDelta", Thought: "thinkingCompleted",
				SummaryStarted: "summaryStarted", SummaryCompleted: "summaryCompleted", StepCompleted: "stepCompleted",
				CallID: "callId", Call: "toolCall", ToolID: "toolCallId", Args: "args",
				TaskID: "taskId", WaitMS: "blockUntilMs",
				Tools: map[string]rpc.LiveTool{
					"shellToolCall":  {Name: "Shell", First: "description", Second: "command"},
					"deleteToolCall": {Name: "Delete", First: "path"},
					"globToolCall":   {Name: "Glob", First: "globPattern", Second: "targetDirectory"},
					"grepToolCall":   {Name: "Grep", First: "pattern", Second: "path"},
					"readToolCall":   {Name: "Read", First: "path"},
					"editToolCall":   {Name: "Edit", First: "path"},
					"lsToolCall":     {Name: "LS", First: "path"},
					// Report only a name for tools whose input can contain user content.
					"updateTodosToolCall":         {Name: "TodoWrite"},
					"readTodosToolCall":           {Name: "TodoRead"},
					"createPlanToolCall":          {Name: "CreatePlan"},
					"askQuestionToolCall":         {Name: "AskQuestion"},
					"getMcpToolsToolCall":         {Name: "GetMcpTools"},
					"listMcpResourcesToolCall":    {Name: "ListMcpResources"},
					"readMcpResourceToolCall":     {Name: "ReadMcpResource"},
					"applyAgentDiffToolCall":      {Name: "ApplyAgentDiff"},
					"generateImageToolCall":       {Name: "GenerateImage"},
					"generateVideoToolCall":       {Name: "GenerateVideo"},
					"recordScreenToolCall":        {Name: "RecordScreen"},
					"computerUseToolCall":         {Name: "ComputerUse"},
					"reflectToolCall":             {Name: "Reflect"},
					"createGoalToolCall":          {Name: "CreateGoal"},
					"updateGoalToolCall":          {Name: "UpdateGoal"},
					"getAgentStatusToolCall":      {Name: "GetAgentStatus"},
					"sendToAgentToolCall":         {Name: "SendToAgent"},
					"readAgentTranscriptToolCall": {Name: "ReadAgentTranscript"},
					"createAgentToolCall":         {Name: "CreateAgent"},
					"stopAgentToolCall":           {Name: "StopAgent"},
					"readLintsToolCall":           {Name: "ReadLints"},
					"mcpToolCall":                 {Name: "CallMcpTool", First: "toolName", Second: "name"},
					"semSearchToolCall":           {Name: "SemanticSearch", First: "query"},
					"webSearchToolCall":           {Name: "WebSearch", First: "searchTerm"},
					"taskToolCall":                {Name: "Task", First: "description"},
					"fetchToolCall":               {Name: "Fetch", First: "url"},
					"switchModeToolCall":          {Name: "SwitchMode", First: "targetModeId"},
					"writeShellStdinToolCall":     {Name: "WriteShellStdin"},
					"webFetchToolCall":            {Name: "WebFetch", First: "url"},
					"awaitToolCall":               {Name: "Await", Wait: true},
				},
			},
			Failure: rpc.FailureFields{
				Turn: "turnId", Outcome: "outcome", Error: "error",
				Kind: "kind", Action: "action", Connect: "connectCode", Retryable: "isRetryable",
				Title: "title", Detail: "detail",
			},
		},
		Created: "sessionId",
	}
}
