package antigravity

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ValidID reports whether s looks like a cascade / trajectory id.
func ValidID(s string) bool {
	if n := len(s); n < 8 || n > 128 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == ':' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// Flex is a JSON string that also accepts a number (proto enums).
type Flex string

func (f *Flex) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = Flex(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = Flex(n.String())
	return nil
}

func (f Flex) String() string { return string(f) }

func (f Flex) MarshalJSON() ([]byte, error) { return json.Marshal(string(f)) }

// Int64String is a 64-bit integer that JSON may send as a string or a number.
type Int64String int64

func (n *Int64String) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		*n = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			*n = 0
			return nil
		}
		*n = Int64String(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = Int64String(v)
	return nil
}

func (n Int64String) Int64() int64 { return int64(n) }

func (n Int64String) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(n), 10))
}

// FlexTime accepts RFC3339, unix seconds/milliseconds, or {seconds,nanos}.
type FlexTime struct{ time.Time }

func (t *FlexTime) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		t.Time = time.Time{}
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			t.Time = time.Time{}
			return nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, s); err == nil {
				t.Time = parsed
				return nil
			}
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			t.Time = unixGuess(v)
			return nil
		}
		t.Time = time.Time{}
		return nil
	}
	if b[0] == '{' {
		var obj struct {
			Seconds Int64String `json:"seconds"`
			Nanos   int32       `json:"nanos"`
		}
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		t.Time = time.Unix(obj.Seconds.Int64(), int64(obj.Nanos)).UTC()
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	t.Time = unixGuess(v)
	return nil
}

func unixGuess(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v > 1e12 {
		return time.UnixMilli(v).UTC()
	}
	return time.Unix(v, 0).UTC()
}

func (t FlexTime) MarshalJSON() ([]byte, error) {
	if t.Time.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(t.Time.UTC().Format(time.RFC3339Nano))
}

const (
	runIdle      = "CASCADE_RUN_STATUS_IDLE"
	runRunning   = "CASCADE_RUN_STATUS_RUNNING"
	runCanceling = "CASCADE_RUN_STATUS_CANCELING"
	runBusy      = "CASCADE_RUN_STATUS_BUSY"

	srcSubagent    = "CORTEX_TRAJECTORY_SOURCE_SUBAGENT"
	srcInteractive = "CORTEX_TRAJECTORY_SOURCE_INTERACTIVE_CASCADE"

	termError        = "EXECUTOR_TERMINATION_REASON_ERROR"
	termUserCanceled = "EXECUTOR_TERMINATION_REASON_USER_CANCELED"

	stepPrefix = "CORTEX_STEP_TYPE_"
	statPrefix = "CORTEX_STEP_STATUS_"

	scopeOnce = "PERMISSION_SCOPE_ONCE"

	trajCascade   = "CORTEX_TRAJECTORY_TYPE_CASCADE"
	trajBrowser   = "CORTEX_TRAJECTORY_TYPE_BROWSER"
	trajSideQ     = "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION"
	trajCommit    = "CORTEX_TRAJECTORY_TYPE_COMMIT_MESSAGE_GENERATION"
	trajKnowledge = "CORTEX_TRAJECTORY_TYPE_KNOWLEDGE_GENERATION"
	trajBrain     = "CORTEX_TRAJECTORY_TYPE_BRAIN_UPDATE"
	trajCheck     = "CORTEX_TRAJECTORY_TYPE_CHECKPOINT"
)

var skipTrajectoryType = map[string]bool{
	trajBrowser: true, trajSideQ: true, trajCommit: true,
	trajKnowledge: true, trajBrain: true, trajCheck: true,
	"6": true, "16": true, "20": true, "21": true, "22": true, "23": true,
}

var skipStepType = map[string]bool{
	"CORTEX_STEP_TYPE_CHECKPOINT": true, "CORTEX_STEP_TYPE_EPHEMERAL_MESSAGE": true,
	"CORTEX_STEP_TYPE_SYSTEM_MESSAGE": true, "CORTEX_STEP_TYPE_CONVERSATION_HISTORY": true,
	"CORTEX_STEP_TYPE_KNOWLEDGE_ARTIFACTS": true, "CORTEX_STEP_TYPE_KI_INSERTION": true,
	"CORTEX_STEP_TYPE_DIRECTORY_RULES": true, "CORTEX_STEP_TYPE_SUGGESTED_RESPONSES": true,
	"CORTEX_STEP_TYPE_FINISH": true, "CORTEX_STEP_TYPE_DUMMY": true,
	"1": true, "2": true, "23": true, "27": true, "90": true, "98": true, "99": true, "101": true, "116": true, "139": true,
}

func skipTraj(typ, source Flex) bool {
	if skipTrajectoryType[typ.String()] {
		return true
	}
	s := source.String()
	return s == srcSubagent || s == "16"
}

func skipStep(typ Flex) bool { return skipStepType[typ.String()] }

func IsRunning(st Flex) bool { return isRunning(st) }

func isRunning(st Flex) bool {
	switch st.String() {
	case runRunning, runCanceling, runBusy, "2", "3", "4":
		return true
	}
	return false
}

func isIdle(st Flex) bool {
	s := st.String()
	return s == runIdle || s == "1" || s == "" || s == "0" || s == "CASCADE_RUN_STATUS_UNSPECIFIED"
}

func stepBusy(st Flex) bool {
	switch st.String() {
	case "CORTEX_STEP_STATUS_RUNNING", "CORTEX_STEP_STATUS_PENDING", "CORTEX_STEP_STATUS_GENERATING",
		"CORTEX_STEP_STATUS_QUEUED", "CORTEX_STEP_STATUS_WAITING",
		"1", "2", "8", "9", "11":
		return true
	}
	return false
}

func stepFailed(st Flex) bool {
	switch st.String() {
	case "CORTEX_STEP_STATUS_ERROR", "CORTEX_STEP_STATUS_CANCELED", "CORTEX_STEP_STATUS_INTERRUPTED",
		"6", "7", "12":
		return true
	}
	return false
}

// TrajectorySummary is one value of GetAllCascadeTrajectories. CascadeID is
// its map key, the conversation id every other call takes; TrajectoryID is
// a different id the summary carries itself.
type TrajectorySummary struct {
	CascadeID                       string          `json:"-"`
	Summary                         string          `json:"summary"`
	StepCount                       int             `json:"stepCount"`
	LastModifiedTime                FlexTime        `json:"lastModifiedTime"`
	TrajectoryID                    string          `json:"trajectoryId"`
	Status                          Flex            `json:"status"`
	CreatedTime                     FlexTime        `json:"createdTime"`
	WaitingSteps                    []StepWithIndex `json:"waitingSteps"`
	Workspaces                      []Workspace     `json:"workspaces"`
	Source                          Flex            `json:"source"`
	NotFullyIdle                    bool            `json:"notFullyIdle"`
	TrajectoryType                  Flex            `json:"trajectoryType"`
	Killed                          bool            `json:"killed"`
	Interrupted                     bool            `json:"interrupted"`
	LatestExecutorTerminationReason Flex            `json:"latestExecutorTerminationReason"`
	HasRunningSubagents             bool            `json:"hasRunningSubagents"`
	ForkParentConversationID        string          `json:"forkParentConversationId"`
	LatestNotifyUserStep            *StepWithIndex  `json:"latestNotifyUserStep"`
}

type Workspace struct {
	WorkspaceFolderAbsoluteURI string `json:"workspaceFolderAbsoluteUri"`
}

type StepWithIndex struct {
	Step      Step `json:"step"`
	StepIndex int  `json:"stepIndex"`
}

type GetAllTrajectoriesRequest struct {
	ExcludeSubtrajectories bool `json:"excludeSubtrajectories"`
}

type GetAllTrajectoriesResponse struct {
	TrajectorySummaries map[string]TrajectorySummary `json:"trajectorySummaries"`
}

// Parents keys the summaries by cascade id and keeps the conversations a
// person opened; skipped holds the ids it dropped.
func (r GetAllTrajectoriesResponse) Parents() (parents map[string]TrajectorySummary, skipped map[string]bool) {
	parents, skipped = map[string]TrajectorySummary{}, map[string]bool{}
	for id, s := range r.TrajectorySummaries {
		s.CascadeID = id
		if !ParentOnly(s) {
			skipped[id] = true
			continue
		}
		parents[id] = s
	}
	return parents, skipped
}

type GetStepsRequest struct {
	CascadeID  string `json:"cascadeId"`
	StepOffset int    `json:"stepOffset,omitempty"`
}

type GetStepsResponse struct {
	Steps []Step `json:"steps"`
}

type Step struct {
	Type                 Flex                  `json:"type"`
	Status               Flex                  `json:"status"`
	Metadata             *StepMetadata         `json:"metadata,omitempty"`
	Error                *ErrorDetails         `json:"error,omitempty"`
	RequestedInteraction *RequestedInteraction `json:"requestedInteraction,omitempty"`
	UserInput            *UserInput            `json:"userInput,omitempty"`
	PlannerResponse      *Planner              `json:"plannerResponse,omitempty"`
	RunCommand           *RunCommand           `json:"runCommand,omitempty"`
	AskQuestion          *AskQuestion          `json:"askQuestion,omitempty"`
	NotifyUser           *NotifyUser           `json:"notifyUser,omitempty"`
	ErrorMessage         *ErrorMessage         `json:"errorMessage,omitempty"`
	ViewFile             *ViewFile             `json:"viewFile,omitempty"`
	GrepSearch           *GrepSearch           `json:"grepSearch,omitempty"`
	CodeAction           *CodeAction           `json:"codeAction,omitempty"`
	FileChange           *FileChange           `json:"fileChange,omitempty"`
	SearchWeb            *SearchWeb            `json:"searchWeb,omitempty"`
	ReadURLContent       *ReadURL              `json:"readUrlContent,omitempty"`
	ListDirectory        *ListDirectory        `json:"listDirectory,omitempty"`
	Find                 *Find                 `json:"find,omitempty"`
	McpTool              *MCPTool              `json:"mcpTool,omitempty"`
	CommandStatus        *CommandStatus        `json:"commandStatus,omitempty"`
	Generic              *Generic              `json:"generic,omitempty"`
}

// Generic is a GENERIC step: a task boundary (args.focus) or a plan update
// (args.steps). Only the render title is read.
type Generic struct {
	Args   map[string]json.RawMessage `json:"args"`
	Result *struct {
		StepRenderInfo *struct {
			Hidden bool   `json:"hidden"`
			Title  string `json:"title"`
		} `json:"stepRenderInfo"`
	} `json:"result"`
}

func (g *Generic) Hidden() bool {
	return g != nil && g.Result != nil && g.Result.StepRenderInfo != nil && g.Result.StepRenderInfo.Hidden
}

func (g *Generic) Name() string {
	if g != nil {
		if _, ok := g.Args["steps"]; ok {
			return "plan"
		}
	}
	return "task"
}

func (g *Generic) Title() string {
	if g == nil || g.Result == nil || g.Result.StepRenderInfo == nil {
		return ""
	}
	return g.Result.StepRenderInfo.Title
}

type StepMetadata struct {
	CreatedAt   FlexTime `json:"createdAt"`
	ToolSummary string   `json:"toolSummary"`
	ToolAction  string   `json:"toolAction"`
}

// ErrorDetails keeps only what is shown; fullError (a stack trace) and
// modelErrorMessage are never decoded.
type ErrorDetails struct {
	UserErrorMessage string `json:"userErrorMessage"`
	ShortError       string `json:"shortError"`
}

func (e *ErrorDetails) Shown() string {
	if e == nil {
		return ""
	}
	if s := oneLine(e.UserErrorMessage); s != "" {
		return s
	}
	return oneLine(e.ShortError)
}

type RequestedInteraction struct {
	Permission          *PermissionSpec `json:"permission,omitempty"`
	AskQuestion         *AskQuestion    `json:"askQuestion,omitempty"`
	RunCommand          json.RawMessage `json:"runCommand,omitempty"`
	ApprovalInteraction json.RawMessage `json:"approvalInteraction,omitempty"`
	Elicitation         json.RawMessage `json:"elicitation,omitempty"`
	Deploy              json.RawMessage `json:"deploy,omitempty"`
	OpenBrowserURL      json.RawMessage `json:"openBrowserUrl,omitempty"`
	Mcp                 json.RawMessage `json:"mcp,omitempty"`
	FilePermission      json.RawMessage `json:"filePermission,omitempty"`
}

func (r *RequestedInteraction) Kind() string {
	if r == nil {
		return ""
	}
	switch {
	case r.Permission != nil:
		return "permission"
	case len(r.RunCommand) > 0 && string(r.RunCommand) != "null":
		return "command"
	case r.AskQuestion != nil:
		return "question"
	case len(r.ApprovalInteraction) > 0 && string(r.ApprovalInteraction) != "null":
		return "approval"
	default:
		return "other"
	}
}

type PermissionSpec struct {
	Reason            string `json:"reason"`
	ActionDescription string `json:"actionDescription"`
}

type UserInput struct {
	Items        []TextOrScope `json:"items"`
	Query        string        `json:"query"`
	UserResponse string        `json:"userResponse"`
}

type TextOrScope struct {
	Text string `json:"text,omitempty"`
}

type Planner struct {
	Response         string `json:"response"`
	ModifiedResponse string `json:"modifiedResponse"`
	Thinking         string `json:"thinking"`
}

func (p *Planner) Body() string {
	if p == nil {
		return ""
	}
	if p.ModifiedResponse != "" {
		return p.ModifiedResponse
	}
	return p.Response
}

type RunCommand struct {
	CommandLine         string `json:"commandLine"`
	ProposedCommandLine string `json:"proposedCommandLine"`
	Cwd                 string `json:"cwd"`
}

func (r *RunCommand) Line() string {
	if r == nil {
		return ""
	}
	if r.ProposedCommandLine != "" {
		return r.ProposedCommandLine
	}
	return r.CommandLine
}

type AskQuestion struct {
	Questions []Question `json:"questions"`
}

type Question struct {
	Question      string        `json:"question"`
	Options       []QuestionOpt `json:"options"`
	IsMultiSelect bool          `json:"isMultiSelect"`
}

type QuestionOpt struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type NotifyUser struct {
	NotificationContent string `json:"notificationContent"`
	IsBlocking          bool   `json:"isBlocking"`
	AskForUserFeedback  bool   `json:"askForUserFeedback"`
}

func (n *NotifyUser) Waiting() bool {
	return n != nil && n.IsBlocking && n.AskForUserFeedback
}

type ErrorMessage struct {
	Error *ErrorDetails `json:"error"`
}

type ViewFile struct {
	AbsolutePathURI string `json:"absolutePathUri"`
}

type GrepSearch struct {
	Query         string `json:"query"`
	SearchPathURI string `json:"searchPathUri"`
}

type CodeAction struct {
	Description string `json:"description"`
}

type FileChange struct {
	AbsolutePathURI string `json:"absolutePathUri"`
}

type SearchWeb struct {
	Query string `json:"query"`
}

type ReadURL struct {
	URL string `json:"url"`
}

type ListDirectory struct {
	DirectoryPathURI string `json:"directoryPathUri"`
}

type Find struct {
	Pattern         string `json:"pattern"`
	SearchDirectory string `json:"searchDirectory"`
}

type MCPTool struct {
	ServerName string `json:"serverName"`
	ToolCall   *struct {
		Name string `json:"name"`
	} `json:"toolCall"`
}

type CommandStatus struct {
	CommandLine string `json:"commandLine"`
}

type SendRequest struct {
	CascadeID       string         `json:"cascadeId"`
	Items           []TextOrScope  `json:"items"`
	CascadeConfig   *CascadeConfig `json:"cascadeConfig,omitempty"`
	ClientMessageID string         `json:"clientMessageId"`
}

type CascadeConfig struct {
	PlannerConfig *PlannerConfig `json:"plannerConfig,omitempty"`
}

type PlannerConfig struct {
	RequestedModel json.RawMessage `json:"requestedModel,omitempty"`
	ToolConfig     *ToolConfig     `json:"toolConfig,omitempty"`
}

type ToolConfig struct {
	RunCommand struct {
		AutoCommandConfig struct {
			AutoExecutionPolicy string `json:"autoExecutionPolicy"`
		} `json:"autoCommandConfig"`
	} `json:"runCommand"`
}

func TerminalPreference(mode string) *ToolConfig {
	policy := map[string]string{"ask": "OFF", "sandbox": "PROCEED_IN_SANDBOX", "auto": "AUTO", "eager": "EAGER"}[mode]
	if policy == "" {
		return nil
	}
	config := new(ToolConfig)
	config.RunCommand.AutoCommandConfig.AutoExecutionPolicy = "CASCADE_COMMANDS_AUTO_EXECUTION_" + policy
	return config
}

type StartCascadeRequest struct {
	WorkspaceUris  []string `json:"workspaceUris,omitempty"`
	Source         string   `json:"source"`
	TrajectoryType string   `json:"trajectoryType"`
	RequestedModel string   `json:"requestedModel,omitempty"`
}

type StartCascadeResponse struct {
	CascadeID string `json:"cascadeId"`
}

type CancelRequest struct {
	CascadeID string `json:"cascadeId"`
}

// InteractionTrajectoryID is the id HandleCascadeUserInteraction gets in
// interaction.trajectoryId (the top-level cascadeId is the conversation).
// Not yet confirmed against a live hub.
func InteractionTrajectoryID(s TrajectorySummary) string {
	if s.TrajectoryID != "" {
		return s.TrajectoryID
	}
	return s.CascadeID
}

type HandleInteractionRequest struct {
	CascadeID   string                 `json:"cascadeId"`
	Interaction CascadeUserInteraction `json:"interaction"`
}

type CascadeUserInteraction struct {
	TrajectoryID        string              `json:"trajectoryId"`
	StepIndex           int                 `json:"stepIndex"`
	Permission          *PermissionDecision `json:"permission,omitempty"`
	RunCommand          *RunCommandDecision `json:"runCommand,omitempty"`
	AskQuestion         *QuestionDecision   `json:"askQuestion,omitempty"`
	ApprovalInteraction *ApprovalDecision   `json:"approvalInteraction,omitempty"`
}

type PermissionDecision struct {
	Allow bool   `json:"allow"`
	Scope string `json:"scope"`
}

type RunCommandDecision struct {
	Confirm             bool   `json:"confirm"`
	ProposedCommandLine string `json:"proposedCommandLine,omitempty"`
}

type QuestionDecision struct {
	Cancelled bool             `json:"cancelled,omitempty"`
	Responses []QuestionAnswer `json:"responses,omitempty"`
}

type QuestionAnswer struct {
	Question          string   `json:"question,omitempty"`
	SelectedOptionIDs []string `json:"selectedOptionIds,omitempty"`
	WriteInResponse   string   `json:"writeInResponse,omitempty"`
	Skipped           bool     `json:"skipped,omitempty"`
}

type ApprovalDecision struct {
	Confirm bool `json:"confirm"`
}

type GetModelsResponse struct {
	ClientModelConfigs []ClientModelConfig `json:"clientModelConfigs"`
}

// GetModelConfigDataResponse is GetCascadeModelConfigData's answer (2.35.x);
// GetCascadeModelConfigs answers {} there.
type GetModelConfigDataResponse struct {
	ClientModelConfigs         []ClientModelConfig `json:"clientModelConfigs"`
	DefaultOverrideModelConfig *struct {
		ModelOrAlias json.RawMessage `json:"modelOrAlias"`
	} `json:"defaultOverrideModelConfig"`
}

// ModelsOf lists the enabled configs. Default is the one equal to def (the
// default override), else the first recommended one.
func ModelsOf(configs []ClientModelConfig, def json.RawMessage) []Model {
	var out []Model
	defID := modelAliasID(def)
	picked := -1
	for _, c := range configs {
		if c.Disabled {
			continue
		}
		id := c.ID()
		if id == "" {
			continue
		}
		name := c.Label
		if name == "" {
			name = id
		}
		if picked < 0 && defID != "" && modelAliasID(c.ModelOrAlias) == defID {
			picked = len(out)
		}
		out = append(out, Model{ID: id, Name: name, Raw: c.ModelOrAlias, recommended: c.IsRecommended})
	}
	if picked < 0 {
		for i, m := range out {
			if m.recommended {
				picked = i
				break
			}
		}
	}
	if picked >= 0 {
		out[picked].Default = true
	}
	return out
}

// DefaultModel is the raw modelOrAlias of the Default model, or nil.
func DefaultModel(models []Model) json.RawMessage {
	for _, m := range models {
		if m.Default && len(m.Raw) > 0 {
			return m.Raw
		}
	}
	return nil
}

type ClientModelConfig struct {
	Label         string          `json:"label"`
	ModelOrAlias  json.RawMessage `json:"modelOrAlias"`
	Disabled      bool            `json:"disabled"`
	IsRecommended bool            `json:"isRecommended"`
	ModelID       string          `json:"modelId"`
}

func (c ClientModelConfig) ID() string {
	if c.ModelID != "" {
		return c.ModelID
	}
	return modelAliasID(c.ModelOrAlias)
}

func modelAliasID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var o struct {
		Model string `json:"model"`
		Alias string `json:"alias"`
	}
	if json.Unmarshal(raw, &o) == nil {
		if o.Model != "" {
			return o.Model
		}
		return o.Alias
	}
	return ""
}

type Model struct {
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Default bool            `json:"default,omitempty"`
	Raw     json.RawMessage `json:"-"`

	recommended bool
}

type Ask struct {
	ToolCallID string      `json:"tool_call_id"`
	Kind       string      `json:"kind"`
	Title      string      `json:"title,omitempty"`
	Detail     string      `json:"detail,omitempty"`
	Oversize   bool        `json:"oversize,omitempty"`
	Shortened  bool        `json:"shortened,omitempty"` // the title or detail was cut to fit: only a refusal may answer it
	Options    []AskOption `json:"options"`
	StepIndex  int         `json:"-"`
	Questions  []Question  `json:"questions,omitempty"`
}

// AskAnswer is one question's reply from the client (answers[]).
type AskAnswer struct {
	OptionIDs []string `json:"option_ids"`
	Text      string   `json:"text"`
}

type AskOption struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

func clip(s string, n int) string {
	if n <= 0 || s == "" {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xc0 == 0x80 {
		cut--
	}
	if cut == 0 {
		cut = n
	}
	return strings.TrimRight(s[:cut], "\n\r\t ")
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}
