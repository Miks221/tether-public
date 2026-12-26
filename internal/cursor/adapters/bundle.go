package adapters

import (
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
)

// Autonomy is whether a registered mode may edit files or run commands on
// its own. Unmeasured means that has not been observed, so a switch to the
// mode is not reported as raising autonomy.
type Autonomy int

const (
	// AutonomyUnmeasured: it has not been observed whether this mode edits
	// files or runs commands on its own, so a switch to it is not an escalation.
	AutonomyUnmeasured Autonomy = iota
	// AutonomyEdits: the mode can edit files or run commands on its own.
	// A switch into it is an escalation. A registry leaves this unset until
	// that has been observed for the mode.
	AutonomyEdits
)

// Mode is one mode a version's switch-mode interaction can name.
type Mode struct {
	ID       string
	Name     string
	Autonomy Autonomy
}

// Enums are one daemon's JSON names for the states tether compares.
type Enums struct {
	SessionIdle          string
	SessionRunning       string
	SessionAwaitingInput string
	OutcomeFailed        string
	OutcomeInterrupted   string
	OutcomeCompleted     string
	DeliveryQueue        string
	Deliveries           []string
	InteractionAccepted  string
	InteractionResolved  string
}

// ExecApproval is how a shell approval is named in a snapshot and in the
// answer. The answer is the snapshot key's approved field, not an
// interactionResponse.
type ExecApproval struct {
	Key           string
	OperationType string
	Approved      string
	ToolCall      string // request id, consumed and not shown
	Offered       string // allowlist entries the approval offers
}

// Interaction is one daemon's snapshot and answer vocabulary. Version
// adapters fill the strings. The node fails closed when a name is empty
// or a snapshot uses a name that is not here.
type Interaction struct {
	Session  string
	Snapshot string
	Items    string
	ID       string
	Turn     string
	Query    string
	QueryID  string // the query's number next to its one branch; the answer carries it back
	Response string
	Status   string
	Approved string // object key inside a decision response
	Rejected string
	Success  string // a body must never be sent under this key

	ExecOp      string
	ExecType    string
	ExecTool    string // tool call id on the approval request
	ExecOffered string // offered allowlist entries on the approval request
	OpWrite     string
	OpRead      string
	OpDelete    string
	OpMCP       string
	OpNone      string // full unspecified enum
	OpBare      string // the bare unspecified word

	BranchShell  string
	BranchWrite  string
	BranchRead   string
	BranchDelete string
	BranchMCP    string

	Shell      ShellNames
	Write      WriteNames
	ReadPath   string
	DeletePath string
	MCP        MCPNames
	Form       FormNames
	Ask        AskNames
	Search     DecisionNames
	Fetch      DecisionNames
	Image      DecisionNames
	Mode       ModeNames
	Plan       PlanNames
	AuthQuery  string
	AuthServer string
	AuthURL    string
	AuthAnswer string
	SCMQuery   string
	SCMRepo    string
	SCMHost    string
	SCMAnswer  string
	Cloud      []string
	Reply      []string
}

// ShellNames are the fields of a shell approval the node knows.
type ShellNames struct {
	Command, WorkingDirectory, Timeout, Reason              string
	SandboxEnabled, SandboxAvailable, NotAllowed, Allowlist string
	Suggested, SmartReason, SmartRequest, HookSource        string
}

// WriteNames are the fields of a write approval. Before, after and the
// diff text are known so they do not fail closed; the node does not
// forward them.
type WriteNames struct {
	Path, Reason, IsNewFile, Diff, Before, After, BlockReason string
}

// MCPNames are the fields of an MCP tool approval. Provider identifies the
// server; it starts with UserPrefix when the server comes from the user's
// own configuration, and the rest is then the server's name there. Name
// repeats the provider and the tool. Destructive and the fields of the
// second and third line may be absent.
type MCPNames struct {
	Name, ToolName, ToolTitle, Provider, Args, Destructive string
	Source, Reason, Allowlist, AllowEntry                  string
	SmartReason, SmartRequest                              string
	UserPrefix                                             string
}

// FormNames is an MCP elicitation and its answer.
type FormNames struct {
	Key, Schema, Message, Accept, Decline, Cancel, Content string
}

// AskNames is a question. The query holds the question under Args next to
// ToolCall; the answer holds a Success list or a Skip reason under Result.
type AskNames struct {
	Query, Response, Title, Questions, ID, Prompt, Multiple, Options, Label, Answers, Other string
	Args, ToolCall, Markdown, RunAsync, AsyncOrigin                                         string
	Result, Success, QuestionID, Selected, Skip, SkipReason, Skipped                        string
}

// DecisionNames is a web search, fetch or image approval.
type DecisionNames struct {
	Query, Response, Primary, PrimaryLabel string
	Extra                                  []Labeled
}

// Labeled is one extra parameter a decision shows.
type Labeled struct {
	Key, Label string
	Mono       bool
}

// ModeNames is a switch-mode request.
type ModeNames struct {
	Query, Args, Target, Explanation, Response string
}

// PlanNames is a create-plan request. The node shows the name, the
// overview and how many steps there are.
type PlanNames struct {
	Query, Name, Overview, Steps string
}

// RejectOnly is an interaction the phone may only decline. The answer is
// {Response: {Rejected: {ReasonField: Reason}}}; Reason is the fixed text.
type RejectOnly struct {
	Response    string
	Rejected    string
	ReasonField string
	Reason      string
}

// SessionList names one daemon's session list: the fields of the request
// tether sends and those of each session it reads back.
type SessionList struct {
	AllWorkspaces   string // request: every workspace's sessions
	IncludeArchived string // request: archived ones too (tether asks for none)

	Sessions    string // answer: the sessions; absent when there are none
	ID          string
	Status      string
	RunningTurn string // the turn that runs or waits for input
	QueuedTurns string
	LastOutcome string // how the last finished turn ended
	UpdatedAt   string
	Parent      string // set on a subagent's session
	SideChat    string // set on a side chat
	Model       string // the session's model id, when the list carries one
}

// DaemonSend names one daemon's SendMessage and CancelQueuedTurn. The
// strings are that version's JSON names.
type DaemonSend struct {
	Session   string // request: the session
	Text      string
	MessageID string
	Options   string // the turn options object
	OmitFiles string // turn option: do not attach the request-context file contents
	HostHooks string // turn option: this host runs the turn hooks
	Turn      string // answer, and CancelQueuedTurn: the turn
	Delivered string // answer: how the daemon took the message
	Running   string // answer: the turn that is running, when one is
}

// DaemonCreate names CreateSession. The client chooses the session id.
// The answer has no fields. PolicyUser is the interaction-policy value
// the Agents window sets so questions surface to the user.
type DaemonCreate struct {
	Session    string
	Client     string // clientInstanceId, also sent on the first prompt
	Options    string
	Paths      string // workspace folder paths inside Options
	Policy     string
	PolicyUser string
}

// DaemonModels names ListModels and the requestedModel on the first
// SendMessage. Value is the JSON name of a parameter value and of an
// option value; both are the same word in this daemon.
type DaemonModels struct {
	Models     string
	ID         string
	Name       string
	Params     string
	ParamID    string
	Value      string
	Boolean    string
	Options    string
	MaxOnly    string
	Variants   string
	VarMax     string
	VarDefault string // the non-max default variant
	Requested  string
	MaxMode    string
	Default    string // ListModels: the model id a conversation with none uses
}

// Bundle is everything one Cursor version registers for Molten. The names
// are filled in by that version's package; this type is not version-specific.
type Bundle struct {
	Surface    *molten.Spec
	Profile    rpc.Profile
	Layout     moltendb.Layout
	Modes      []Mode
	Enums      Enums
	List       SessionList
	Send       DaemonSend
	Create     DaemonCreate
	Models     DaemonModels
	Exec       ExecApproval
	RejectOnly []RejectOnly
	Interact   Interaction
}
