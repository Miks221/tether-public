package molten

import "github.com/Miks221/tether-public/internal/cursor/moltendb"

// layout is the session store of Cursor 3.32.25's agent-host daemon.
// Field numbers are those of its agent.v1 turn messages.
func layout() moltendb.Layout {
	return moltendb.Layout{
		RecordTable:         "ItemTable",
		BlockTable:          "cursorDiskKV",
		TurnPrefix:          "agentHost:turns:",
		BlobPrefix:          "agentKv:blob:",
		ManifestKey:         "agentHost:sessionManifest",
		ManifestVersionPath: []string{"manifestVersion"},
		ManifestVersion:     2,
		ManifestTurns:       []string{"listHeads", "turns"},
		RootBlob:            []string{"latestRootBlobIdHex"},
		LastTurn:            "lastTurn",
		Turn: moltendb.TurnFields{
			Agent: 1, AgentUser: 1, AgentSteps: 2, Shell: 2, ShellCommand: 1, CommandText: 1,
			UserText: 1, UserID: 2, UserAt: 25,
			Assistant: 1, AssistantText: 1, AssistantAt: 2,
			ToolCall: 2, ToolCallAt: 59, ToolArgs: 1, ToolResult: 2,
		},
		Tools: map[int]moltendb.Tool{
			1:  {Name: "Shell", Summary: []int{15, 1}, Fail: []int{2, 3, 4, 5, 7}}, // description, command; result is not success
			3:  {Name: "Delete", Summary: []int{1}, Fail: []int{2, 3, 4, 5, 6, 7}}, // path
			4:  {Name: "Glob", Summary: []int{2, 1}},                               // glob_pattern, target_directory
			5:  {Name: "Grep", Summary: []int{1, 2}},                               // pattern, path
			8:  {Name: "Read", Summary: []int{1}},                                  // path
			12: {Name: "Edit", Summary: []int{1}, Fail: []int{2, 3, 4, 6, 7}},      // path; write denied is not success
			13: {Name: "LS", Summary: []int{1}},                                    // path
			14: {Name: "ReadLints", Summary: []int{1}},                             // paths
			15: {Name: "CallMcpTool", Summary: []int{5, 1}},
			16: {Name: "SemanticSearch", Summary: []int{1}}, // query
			18: {Name: "WebSearch", Summary: []int{1}},      // search_term
			19: {Name: "Task", Summary: []int{1}},           // description
			23: {Name: "AskQuestion"},
			24: {Name: "Fetch", Summary: []int{1}},             // url
			25: {Name: "SwitchMode", Summary: []int{1}},        // target_mode_id
			37: {Name: "WebFetch", Summary: []int{1}},          // url
			44: {Name: "GetMcpTools", Summary: []int{2, 3, 1}}, // tool_name, pattern, server
			70: {Name: "CreateGoal"},
		},
		Meta: moltendb.MetaFields{
			Schema: "schemaVersion", ID: "sessionId", Title: "title", Workspaces: "workspacePaths",
			CreatedMs: "createdAtMs", UpdatedMs: "updatedAtMs", Unread: "isUnread", Archived: "isArchived",
		},
		MetaSchema: 1,
		ShellTool:  "Shell",
		// SendAgentHostActionRequest.action, ConversationAction.user_message_action,
		// UserMessageAction.user_message. The text is Turn.UserText.
		HeldTurn:       moltendb.HeldTurn{Prefix: "agentHost:heldTurn:", Action: 2, UserAction: 1, UserMessage: 1},
		SessionListKey: "agentHost:listingProjection",
		// 3.32.25's listing projection no longer carries a model. The session's
		// model is ListSessions' modelId, or requestedModel when that is empty.
		ListingModel: "modelId",
	}
}
