// Package molten registers the Molten spec for Cursor 3.32.25. The names
// that version uses for its renderer, log lines, daemon and session store
// live in this package.
package molten

import (
	"regexp"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	core "github.com/Miks221/tether-public/internal/cursor/molten"
)

// Version is the Cursor version this spec is for.
const Version = "3.32.25"

// rejectReason is the one fixed text both reject-only interactions send.
const rejectReason = "在手机上拒绝"

// logHead is the Electron main-log prefix plus the decision tag. Patterns
// match the whole line: the verdict scan tests them against the line, not
// against the text after the tag.
const logHead = `^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? \[[a-z]+\] \[MoltenAgentsWindow\] `

// surface is shared. Its rules are one sentence family each. Stopping Molten
// is its own rule, so a switch to the built-in window does not depend on it.
var surface = &core.Spec{
	RendererArgs: []string{"--molten-crash-reports"},
	LogTag:       "[MoltenAgentsWindow]",
	LogRules: []core.LogRule{
		{Verdict: core.VerdictMolten, Pattern: regexp.MustCompile(logHead + `Agents Window opens Molten: `)},
		{Verdict: core.VerdictBuiltin, Pattern: regexp.MustCompile(logHead + `Agents Window opens the built-in Agents Window: `)},
		{Verdict: core.VerdictStopping, Pattern: regexp.MustCompile(logHead + `Stopping Molten: `)},
		{Verdict: core.VerdictFailed, Pattern: regexp.MustCompile(logHead + `Molten failed to start`)},
	},
	Root: core.RootLayout{
		Base:              []string{".grok", "agent-host-daemon"},
		DefaultDataFolder: ".cursor",
		Accept: []core.RootPrefix{
			{Parent: ".grok", Prefix: "agent-host-daemon"},
			{Prefix: ".molten-glass"},
			{Prefix: ".cursor-agents"},
		},
		Backends:    "backends",
		Sessions:    "sessions",
		Socket:      "daemon.sock",
		PipePrefix:  "grok-build-desktop",
		PipeHashLen: 12,
	},
}

func init() {
	b := Spec()
	if err := b.Surface.Validate(); err != nil {
		panic(err)
	}
	if err := b.Profile.Validate(); err != nil {
		panic(err)
	}
	if err := b.Layout.Validate(); err != nil {
		panic(err)
	}
	adapters.RegisterMolten(Version, func() adapters.Bundle { return b })
}

// Spec returns the Molten bundle for Cursor 3.32.25.
func Spec() adapters.Bundle {
	return adapters.Bundle{
		Surface: surface,
		Profile: profile(),
		Layout:  layout(),
		Modes:   []adapters.Mode{{ID: "plan", Name: "Plan", Autonomy: adapters.AutonomyUnmeasured}},
		Enums: adapters.Enums{
			SessionIdle:          "AGENT_HOST_SESSION_STATUS_IDLE",
			SessionRunning:       "AGENT_HOST_SESSION_STATUS_RUNNING",
			SessionAwaitingInput: "AGENT_HOST_SESSION_STATUS_AWAITING_INPUT",
			OutcomeFailed:        "AGENT_HOST_TURN_OUTCOME_FAILED",
			OutcomeInterrupted:   "AGENT_HOST_TURN_OUTCOME_INTERRUPTED",
			OutcomeCompleted:     "AGENT_HOST_TURN_OUTCOME_COMPLETED",
			DeliveryQueue:        "AGENT_HOST_SEND_DELIVERY_QUEUE",
			Deliveries: []string{
				"AGENT_HOST_SEND_DELIVERY_UNSPECIFIED",
				"AGENT_HOST_SEND_DELIVERY_QUEUE",
				"AGENT_HOST_SEND_DELIVERY_NOW",
				"AGENT_HOST_SEND_DELIVERY_STEERED",
				"AGENT_HOST_SEND_DELIVERY_INTERRUPTED",
			},
			InteractionAccepted: "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED",
			InteractionResolved: "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED",
		},
		List: adapters.SessionList{
			AllWorkspaces: "allWorkspaces", IncludeArchived: "includeArchived",
			Sessions: "sessions", ID: "sessionId", Status: "status", RunningTurn: "runningTurnId",
			QueuedTurns: "queuedTurnIds", LastOutcome: "lastTurnOutcome", UpdatedAt: "updatedAt",
			Parent: "parent", SideChat: "sideChat", Model: "modelId",
		},
		Send: adapters.DaemonSend{
			Session: "sessionId", Text: "text", MessageID: "messageId",
			Options: "turnOptions", OmitFiles: "omitRequestContextFileContents", HostHooks: "hostFiresTurnHooks",
			Turn: "turnId", Delivered: "deliveredAs", Running: "runningTurnId",
		},
		Create: adapters.DaemonCreate{
			Session: "sessionId", Client: "clientInstanceId", Options: "sessionOptions",
			Paths: "workspacePaths", Policy: "interactionPolicy", PolicyUser: "SURFACE_TO_USER",
		},
		Models: adapters.DaemonModels{
			Models: "models", ID: "modelId", Name: "displayName", Params: "parameters",
			ParamID: "id", Value: "value", Boolean: "isBoolean", Options: "options",
			MaxOnly: "maxModeOnly", Variants: "variants", VarMax: "isMaxMode",
			VarDefault: "isDefaultNonMax", Requested: "requestedModel", MaxMode: "maxMode",
			Default: "defaultModelId",
		},
		Exec: adapters.ExecApproval{
			Key:           "execApproval",
			OperationType: "AGENT_HOST_APPROVAL_OPERATION_TYPE_SHELL",
			Approved:      "approved",
			ToolCall:      "toolCallId",
			Offered:       "offeredAllowlistEntries",
		},
		RejectOnly: []adapters.RejectOnly{
			{Response: "mcpAuthRequestResponse", Rejected: "rejected", ReasonField: "reason", Reason: rejectReason},
			{Response: "connectScmRequestResponse", Rejected: "rejected", ReasonField: "reason", Reason: rejectReason},
		},
		Interact: interactionCatalog(),
	}
}

// interactionCatalog is this daemon's interaction JSON. Shell approval,
// MCP tool approval, switch-mode and the question query are the captured
// shapes; the question answer follows what Molten's own engine sends. The
// MCP fields past the captured ones are the descriptor's. MCP auth, MCP form,
// connect-scm, create-plan, the cloud tools and the non-shell operation
// type names are the descriptor names from the design; their instances
// are still 待实测.
func interactionCatalog() adapters.Interaction {
	return adapters.Interaction{
		Session: "sessionId", Snapshot: "snapshot", Items: "interactions",
		ID: "interactionId", Turn: "turnId", Query: "interactionQuery", QueryID: "id", Response: "interactionResponse",
		Status: "status", Approved: "approved", Rejected: "rejected", Success: "success",
		ExecOp: "operation", ExecType: "type",
		ExecTool: "toolCallId", ExecOffered: "offeredAllowlistEntries",
		OpWrite: "AGENT_HOST_APPROVAL_OPERATION_TYPE_WRITE", OpRead: "AGENT_HOST_APPROVAL_OPERATION_TYPE_READ",
		OpDelete: "AGENT_HOST_APPROVAL_OPERATION_TYPE_DELETE", OpMCP: "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP",
		OpNone: "AGENT_HOST_APPROVAL_OPERATION_TYPE_UNSPECIFIED", OpBare: "UNSPECIFIED",
		BranchShell: "shell", BranchWrite: "write", BranchRead: "read", BranchDelete: "delete", BranchMCP: "mcp",
		Shell: adapters.ShellNames{
			Command: "command", WorkingDirectory: "workingDirectory", Timeout: "timeout", Reason: "reason",
			SandboxEnabled: "isSandboxEnabled", SandboxAvailable: "isSandboxAvailable",
			NotAllowed: "notAllowedCommands", Allowlist: "canAllowlist",
			Suggested: "suggestedAllowlistEntries", SmartReason: "smartModeApprovalReason",
			SmartRequest: "smartModeApprovalRequestId", HookSource: "hookSource",
		},
		Write: adapters.WriteNames{
			Path: "path", Reason: "reason", IsNewFile: "isNewFile", Diff: "diffString", Before: "before", After: "after",
			BlockReason: "blockReason",
		},
		ReadPath: "path", DeletePath: "path",
		MCP: adapters.MCPNames{
			Name: "name", ToolName: "toolName", ToolTitle: "toolTitle", Provider: "providerIdentifier",
			Args: "args", Destructive: "destructiveHint",
			Source: "source", Reason: "reason", Allowlist: "canAllowlist", AllowEntry: "allowlistEntry",
			SmartReason: "smartModeApprovalReason", SmartRequest: "smartModeApprovalRequestId",
			UserPrefix: "user-",
		},
		Form: adapters.FormNames{
			Key: "mcpElicitation", Schema: "requestedSchemaJson", Message: "message",
			Accept: "accept", Decline: "decline", Cancel: "cancel", Content: "content",
		},
		Ask: adapters.AskNames{
			Query: "askQuestionInteractionQuery", Response: "askQuestionInteractionResponse",
			Args: "args", ToolCall: "toolCallId", RunAsync: "runAsync", AsyncOrigin: "asyncOriginalToolCallId",
			Title: "title", Questions: "questions", ID: "id", Prompt: "prompt", Markdown: "promptMarkdown",
			Multiple: "allowMultiple", Options: "options", Label: "label",
			Result: "result", Success: "success", Answers: "answers", QuestionID: "questionId",
			Selected: "selectedOptionIds", Other: "freeformText",
			Skip: "rejected", SkipReason: "reason", Skipped: "The user skipped the questions",
		},
		Search: adapters.DecisionNames{Query: "webSearchRequestQuery", Response: "webSearchRequestResponse", Primary: "query", PrimaryLabel: "搜索词", Extra: []adapters.Labeled{{Key: "explanation", Label: "说明"}}},
		Fetch:  adapters.DecisionNames{Query: "webFetchRequestQuery", Response: "webFetchRequestResponse", Primary: "url", PrimaryLabel: "网址", Extra: []adapters.Labeled{{Key: "explanation", Label: "说明"}}},
		Image: adapters.DecisionNames{Query: "generateImageRequestQuery", Response: "generateImageRequestResponse", Primary: "description", PrimaryLabel: "描述", Extra: []adapters.Labeled{
			{Key: "path", Label: "路径", Mono: true}, {Key: "referenceImages", Label: "参考图", Mono: true},
		}},
		Mode: adapters.ModeNames{
			Query: "switchModeRequestQuery", Args: "args", Target: "targetModeId", Explanation: "explanation",
			Response: "switchModeRequestResponse",
		},
		Plan:      adapters.PlanNames{Query: "createPlanRequestQuery", Name: "name", Overview: "overview", Steps: "steps"},
		AuthQuery: "mcpAuthRequestQuery", AuthServer: "serverName", AuthURL: "serverUrl", AuthAnswer: "mcpAuthRequestResponse",
		SCMQuery: "connectScmRequestQuery", SCMRepo: "repoUrl", SCMHost: "provider", SCMAnswer: "connectScmRequestResponse",
		Cloud: []string{"setupVmEnvironmentRequestQuery", "replaceEnvironmentRequestQuery", "prManagementRequestQuery"},
		Reply: []string{"send_message_reply_response", "sendMessageReplyResponse"},
	}
}
