package antigravity

import (
	"errors"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

func ParentOnly(s TrajectorySummary) bool {
	if s.ForkParentConversationID != "" {
		return false
	}
	return ValidID(s.CascadeID) && !skipTraj(s.TrajectoryType, s.Source)
}

func FolderOf(s TrajectorySummary) string {
	for _, w := range s.Workspaces {
		if p := PathFromURI(w.WorkspaceFolderAbsoluteURI); p != "" {
			return p
		}
	}
	return ""
}

func PathFromURI(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "file://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return ""
		}
		p := parsed.Path
		if parsed.Host != "" && parsed.Host != "localhost" {
			p = "//" + parsed.Host + p
		}
		if filepath.Separator == '\\' && strings.HasPrefix(p, "/") && len(p) >= 3 && p[2] == ':' {
			p = p[1:]
		}
		return filepath.Clean(p)
	}
	if strings.Contains(u, "://") {
		return ""
	}
	return filepath.Clean(u)
}

func FileURI(path string) string {
	p := filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

func ListItem(s TrajectorySummary) db.Conversation {
	title := oneLine(s.Summary)
	if title == "" {
		title = "Untitled"
	}
	updated := s.LastModifiedTime.Time.UnixMilli()
	if s.LastModifiedTime.Time.IsZero() && !s.CreatedTime.Time.IsZero() {
		updated = s.CreatedTime.Time.UnixMilli()
	}
	if updated < 0 {
		updated = 0
	}
	c := db.Conversation{
		ID:        s.CascadeID,
		Title:     title,
		Workspace: FolderOf(s),
		UpdatedAt: updated,
		Status:    "completed",
	}
	if isRunning(s.Status) {
		c.Generating, c.Status = true, "generating"
	}
	c.Asking = HasAsk(s)
	c.LastRowID = int64(s.StepCount)
	return c
}

func HasAsk(s TrajectorySummary) bool {
	for _, w := range s.WaitingSteps {
		if w.Step.RequestedInteraction != nil && w.Step.RequestedInteraction.Kind() != "" {
			return true
		}
	}
	if s.LatestNotifyUserStep != nil && s.LatestNotifyUserStep.Step.NotifyUser.Waiting() {
		return true
	}
	return false
}

// MergeList is the conversation list while the hub is up: every db row
// (conversation_id is the cascade id), with the hub's data over the rows it
// has loaded and the hub's rows the db does not have yet. Ids the hub
// filtered out are dropped. Newest first.
func MergeList(hub []db.Conversation, skipped map[string]bool, offline []db.Conversation) []db.Conversation {
	byID := make(map[string]db.Conversation, len(offline))
	for _, c := range offline {
		if skipped[c.ID] {
			continue
		}
		c.Offline = false
		byID[c.ID] = c
	}
	for _, c := range hub {
		if old, ok := byID[c.ID]; ok {
			if c.Title == "Untitled" && old.Title != "" {
				c.Title = old.Title
			}
			if c.Workspace == "" {
				c.Workspace = old.Workspace
			}
			if c.UpdatedAt == 0 {
				c.UpdatedAt = old.UpdatedAt
			}
		}
		byID[c.ID] = c
	}
	out := make([]db.Conversation, 0, len(byID))
	for _, c := range byID {
		out = append(out, c)
	}
	SortList(out)
	return out
}

// SortList orders conversations newest first, then by id.
func SortList(list []db.Conversation) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].UpdatedAt != list[j].UpdatedAt {
			return list[i].UpdatedAt > list[j].UpdatedAt
		}
		return list[i].ID < list[j].ID
	})
}

func InteractionAsks(id string, s TrajectorySummary) []Ask {
	var out []Ask
	for _, w := range s.WaitingSteps {
		if w.Step.RequestedInteraction == nil {
			continue
		}
		ask, ok := askOf(id, w.StepIndex, &w.Step)
		if !ok {
			continue
		}
		out = append(out, ask)
	}
	return out
}

func Rows(steps []Step) []db.Bubble {
	out := make([]db.Bubble, 0, len(steps))
	for i, st := range steps {
		if skipStep(st.Type) {
			continue
		}
		b, ok := bubbleOf(st, int64(i+1))
		if !ok {
			continue
		}
		if st.Metadata != nil && !st.Metadata.CreatedAt.Time.IsZero() {
			b.CreatedAt = max(st.Metadata.CreatedAt.Time.UnixMilli(), 0)
		}
		out = append(out, b)
	}
	return out
}

func bubbleOf(st Step, rowid int64) (db.Bubble, bool) {
	name := stepName(st.Type)
	failed := stepFailed(st.Status)
	status := "completed"
	if failed {
		status = "failed"
	}
	switch name {
	case "user_input":
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "user", Text: userText(st.UserInput)}, true
	case "planner_response":
		text := st.PlannerResponse.Body()
		if text == "" {
			return db.Bubble{}, false
		}
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "assistant", Text: text}, true
	case "notify_user":
		msg := ""
		if st.NotifyUser != nil {
			msg = st.NotifyUser.NotificationContent
		}
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "assistant", Text: msg}, true
	case "error_message":
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "assistant", Text: errorText(st), Truncated: false}, true
	case "ask_question":
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "assistant", Text: questionText(st.AskQuestion)}, true
	}
	if st.Generic.Hidden() {
		return db.Bubble{}, false
	}
	if st.RequestedInteraction != nil {
		text := ""
		if ask, ok := askOf("", int(rowid-1), &st); ok {
			text = ask.Title
		}
		return db.Bubble{ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "assistant", Text: text}, true
	}
	toolName, summary := toolOf(st)
	if toolName == "" {
		if name == "" {
			return db.Bubble{}, false
		}
		toolName, summary = name, toolFallback(st)
	}
	return db.Bubble{
		ID: strconv.FormatInt(rowid, 10), RowID: rowid, Role: "tool",
		Tool: &db.ToolCall{Name: toolName, Summary: clip(oneLine(summary), 200), Status: status},
	}, true
}

func userText(u *UserInput) string {
	if u == nil {
		return ""
	}
	var b strings.Builder
	for _, it := range u.Items {
		if it.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(it.Text)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	if u.Query != "" {
		return u.Query
	}
	return u.UserResponse
}

func questionText(q *AskQuestion) string {
	if q == nil {
		return ""
	}
	var b strings.Builder
	for _, qq := range q.Questions {
		if qq.Question == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(qq.Question)
	}
	return b.String()
}

func errorText(st Step) string {
	s := ""
	if st.ErrorMessage != nil {
		s = st.ErrorMessage.Error.Shown()
	}
	if s == "" {
		s = st.Error.Shown()
	}
	if s == "" {
		return "error"
	}
	return clip(s, 200)
}

func stepName(typ Flex) string {
	s := typ.String()
	if strings.HasPrefix(s, stepPrefix) {
		return strings.ToLower(s[len(stepPrefix):])
	}
	return numericStep[s]
}

var numericStep = map[string]string{
	"14": "user_input", "15": "planner_response", "21": "run_command", "8": "view_file",
	"7": "grep_search", "5": "code_action", "86": "file_change", "33": "search_web",
	"31": "read_url_content", "9": "list_directory", "25": "find", "38": "mcp_tool",
	"17": "error_message", "82": "notify_user", "138": "ask_question", "28": "command_status",
	"132": "generic",
}

func toolOf(st Step) (name, summary string) {
	if st.Metadata != nil && st.Metadata.ToolSummary != "" {
		summary = st.Metadata.ToolSummary
	}
	name = stepName(st.Type)
	switch {
	case st.Generic != nil || name == "generic":
		name = "task"
		if st.Generic != nil {
			name = st.Generic.Name()
			if t := st.Generic.Title(); t != "" {
				summary = t
			}
		}
	case st.RunCommand != nil || name == "run_command":
		name = "run_command"
		if summary == "" && st.RunCommand != nil {
			summary = st.RunCommand.Line()
		}
	case st.ViewFile != nil || name == "view_file":
		name = "view_file"
		if summary == "" && st.ViewFile != nil {
			summary = PathFromURI(st.ViewFile.AbsolutePathURI)
		}
	case st.GrepSearch != nil || name == "grep_search":
		name = "grep_search"
		if summary == "" && st.GrepSearch != nil {
			summary = st.GrepSearch.Query
		}
	case st.CodeAction != nil || name == "code_action":
		name = "code_action"
		if summary == "" && st.CodeAction != nil {
			summary = st.CodeAction.Description
		}
	case st.FileChange != nil || name == "file_change":
		name = "file_change"
		if summary == "" && st.FileChange != nil {
			summary = PathFromURI(st.FileChange.AbsolutePathURI)
		}
	case st.SearchWeb != nil || name == "search_web":
		name = "search_web"
		if summary == "" && st.SearchWeb != nil {
			summary = st.SearchWeb.Query
		}
	case st.ReadURLContent != nil || name == "read_url_content":
		name = "read_url_content"
		if summary == "" && st.ReadURLContent != nil {
			summary = st.ReadURLContent.URL
		}
	case st.ListDirectory != nil || name == "list_directory":
		name = "list_directory"
		if summary == "" && st.ListDirectory != nil {
			summary = PathFromURI(st.ListDirectory.DirectoryPathURI)
		}
	case st.Find != nil || name == "find":
		name = "find"
		if summary == "" && st.Find != nil {
			summary = st.Find.Pattern
		}
	case st.McpTool != nil || name == "mcp_tool":
		name = "mcp_tool"
		if summary == "" && st.McpTool != nil {
			tool := ""
			if st.McpTool.ToolCall != nil {
				tool = st.McpTool.ToolCall.Name
			}
			if st.McpTool.ServerName != "" && tool != "" {
				summary = st.McpTool.ServerName + "." + tool
			} else if tool != "" {
				summary = tool
			} else {
				summary = st.McpTool.ServerName
			}
		}
	case st.CommandStatus != nil || name == "command_status":
		name = "run_command"
		if summary == "" && st.CommandStatus != nil {
			summary = st.CommandStatus.CommandLine
		}
	default:
		if summary == "" {
			return "", ""
		}
	}
	return name, clip(oneLine(summary), 200)
}

func toolFallback(st Step) string {
	if st.Metadata != nil {
		return st.Metadata.ToolSummary
	}
	return ""
}

func ActivityOf(steps []Step) *protocol.Activity {
	n := len(steps)
	start := 0
	if n > 3 {
		start = n - 3
	}
	var tool *protocol.Activity
	thinking := false
	for _, st := range steps[start:] {
		if skipStep(st.Type) || st.Generic.Hidden() {
			continue
		}
		if stepName(st.Type) == "planner_response" && st.PlannerResponse != nil && st.PlannerResponse.Thinking != "" && st.PlannerResponse.Body() == "" {
			thinking = true
		}
		if stepBusy(st.Status) {
			if name, summary := toolOf(st); name != "" && name != "planner_response" && name != "user_input" && name != "notify_user" && name != "ask_question" {
				tool = &protocol.Activity{Kind: protocol.ActivityTool, Name: name, Summary: summary}
			}
		}
	}
	if tool != nil {
		return tool
	}
	if thinking {
		return &protocol.Activity{Kind: protocol.ActivityThinking}
	}
	return &protocol.Activity{Kind: protocol.ActivityWorking}
}

func askOf(id string, idx int, st *Step) (Ask, bool) {
	ri := st.RequestedInteraction
	if ri == nil {
		return Ask{}, false
	}
	callID := strconv.Itoa(idx)
	switch ri.Kind() {
	case "permission":
		title := oneLine(ri.Permission.ActionDescription)
		detail := oneLine(ri.Permission.Reason)
		if title == "" {
			title, detail = detail, ""
		}
		return Ask{
			ToolCallID: callID, Kind: "permission", StepIndex: idx,
			Title: clip(title, 500), Detail: clip(detail, 500), Shortened: len(title) > 500 || len(detail) > 500,
			Options: []AskOption{{ID: "allow", Name: "Allow"}, {ID: "deny", Name: "Deny"}},
		}, true
	case "command":
		line := ""
		if st.RunCommand != nil {
			line = oneLine(st.RunCommand.Line())
		}
		return Ask{
			ToolCallID: callID, Kind: "command", StepIndex: idx,
			Title: "Run command", Detail: clip(line, 500), Shortened: len(line) > 500,
			Options: []AskOption{{ID: "confirm", Name: "Allow"}, {ID: "skip", Name: "Skip"}},
		}, true
	case "question":
		q := ri.AskQuestion
		var opts []AskOption
		var qs []Question
		if q != nil {
			qs = q.Questions
		}
		n := 0
		if len(qs) > 128 {
			return Ask{ToolCallID: callID, Kind: "question", StepIndex: idx, Oversize: true, Options: []AskOption{}}, true
		}
		for _, one := range qs {
			n += len(one.Question)
			if len(one.Options) > 256 {
				return Ask{ToolCallID: callID, Kind: "question", StepIndex: idx, Oversize: true, Options: []AskOption{}}, true
			}
			for _, o := range one.Options {
				n += len(o.Text)
			}
		}
		if n > 96<<10 {
			return Ask{ToolCallID: callID, Kind: "question", StepIndex: idx, Oversize: true, Options: []AskOption{}}, true
		}
		title := ""
		if len(qs) > 0 {
			title = qs[0].Question
			if len(qs) == 1 {
				for _, o := range qs[0].Options {
					oid := o.ID
					if oid == "" {
						oid = o.Text
					}
					opts = append(opts, AskOption{ID: oid, Name: o.Text})
				}
			}
		}
		opts = append(opts, AskOption{ID: "dismiss", Name: "Skip"})
		return Ask{
			ToolCallID: callID, Kind: "question", StepIndex: idx,
			Title: title, Options: opts, Questions: qs,
		}, true
	case "approval":
		return Ask{
			ToolCallID: callID, Kind: "approval", StepIndex: idx,
			Title:   "Confirm",
			Options: []AskOption{{ID: "confirm", Name: "Allow"}, {ID: "skip", Name: "Skip"}},
		}, true
	default:
		return Ask{
			ToolCallID: callID, Kind: "other", StepIndex: idx,
			Title: "Handle on the computer",
		}, true
	}
}

// QuestionResponses builds one hub response per card question. answers is
// the multi-question form; optionID/text is the one-question form.
func QuestionResponses(ask Ask, answers []AskAnswer, optionID, text string) ([]QuestionAnswer, error) {
	qs := ask.Questions
	if len(answers) > 0 {
		if len(answers) != len(qs) {
			return nil, errAskAnswers
		}
		out := make([]QuestionAnswer, len(qs))
		for i, q := range qs {
			a := answers[i]
			ids, err := filterOptionIDs(q, a.OptionIDs)
			if err != nil {
				return nil, err
			}
			out[i] = QuestionAnswer{Question: q.Question, SelectedOptionIDs: ids, WriteInResponse: a.Text}
			if len(ids) == 0 && a.Text == "" {
				out[i].Skipped = true
			}
		}
		return out, nil
	}
	if len(qs) != 1 {
		return nil, errAskAnswers
	}
	a := AskAnswer{Text: text}
	if optionID != "" && optionID != "answer" && optionID != "dismiss" {
		a.OptionIDs = []string{optionID}
	}
	if len(a.OptionIDs) == 0 && a.Text == "" {
		return nil, errAskAnswers
	}
	return QuestionResponses(ask, []AskAnswer{a}, "", "")
}

func filterOptionIDs(q Question, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 1 && !q.IsMultiSelect {
		return nil, errAskAnswers
	}
	allow := map[string]bool{}
	for _, o := range q.Options {
		if o.ID != "" {
			allow[o.ID] = true
		}
		if o.Text != "" {
			allow[o.Text] = true
		}
	}
	var out []string
	for _, id := range ids {
		if !allow[id] {
			return nil, errAskAnswers
		}
		out = append(out, id)
	}
	return out, nil
}

var errAskAnswers = errors.New("antigravity question answers do not match the card")

func SliceBubbles(rows []db.Bubble, after, before int64, limit int) db.Page {
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	if limit > db.MaxLimit {
		limit = db.MaxLimit
	}
	out := rows
	page := db.Page{Bubbles: []db.Bubble{}}
	if after > 0 {
		cut := 0
		for cut < len(out) && out[cut].RowID <= after {
			cut++
		}
		out = out[cut:]
	}
	if before > 0 {
		cut := len(out)
		for cut > 0 && out[cut-1].RowID >= before {
			cut--
		}
		out = out[:cut]
		if len(out) > limit {
			out = out[len(out)-limit:]
		}
		page.Bubbles = out
		if len(out) > 0 {
			page.NextAfterRowID = out[len(out)-1].RowID
			if len(rows) > 0 && out[0].RowID > rows[0].RowID {
				page.NextBeforeRowID = out[0].RowID
			}
		}
		return page
	}
	if after == 0 && before == 0 && len(out) > limit {
		out = out[len(out)-limit:]
		page.NextBeforeRowID = out[0].RowID
	} else if len(out) > limit {
		out = out[:limit]
	}
	page.Bubbles = out
	if len(out) > 0 {
		page.NextAfterRowID = out[len(out)-1].RowID
	} else {
		page.NextAfterRowID = after
	}
	return page
}

func EndReason(s TrajectorySummary) string {
	if s.Interrupted || s.LatestExecutorTerminationReason.String() == termUserCanceled || s.LatestExecutorTerminationReason.String() == "2" {
		if s.Interrupted && s.LatestExecutorTerminationReason.String() != termUserCanceled && s.LatestExecutorTerminationReason.String() != "2" {
			return "interrupted"
		}
		return "user_canceled"
	}
	if s.LatestExecutorTerminationReason.String() == termError || s.LatestExecutorTerminationReason.String() == "1" {
		return "error"
	}
	return ""
}
