// Package rpc is tether's client for the local agent-host daemon behind
// Cursor's Molten Agents window: Connect-JSON over cleartext HTTP/2 on one
// explicitly held connection to a unix socket (a named pipe on Windows).
//
// The daemon has no token: any process of the user that reaches the socket
// can make the agent run tools. So the package only ever calls the thirteen
// methods of the Method enum, re-checks every request path against the set
// fixed when the client was built, checks who is at the other end before
// sending anything, and never logs or returns a request or response body.
//
// Nothing here knows Cursor's names. The service, method names, file names
// and JSON fields come from the Profile the caller registers per Cursor
// version.
package rpc

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
)

// Method is one of the thirteen daemon methods tether may call. Only this
// package can make one; the zero Method is none of them. The thirteen are
// functions rather than variables, and the package decides by id, so no
// other package can change what a Method is taken for.
type Method struct{ id uint8 }

const (
	idDaemonInfo = iota + 1
	idListSessions
	idSendMessage
	idInterrupt
	idCancelQueued
	idWatchInteractions
	idRespond
	idCreateSession
	idListModels
	idSendAction
	idPushPermissions
	idSetTitle
	idAttach

	methodCount = idAttach
)

// GetDaemonInfo is the handshake's method; Call refuses it.
func GetDaemonInfo() Method            { return Method{idDaemonInfo} }
func ListSessions() Method             { return Method{idListSessions} }
func SendMessage() Method              { return Method{idSendMessage} }
func InterruptTurn() Method            { return Method{idInterrupt} }
func CancelQueuedTurn() Method         { return Method{idCancelQueued} }
func WatchSessionInteractions() Method { return Method{idWatchInteractions} }
func RespondToInteraction() Method     { return Method{idRespond} }
func CreateSession() Method            { return Method{idCreateSession} }
func ListModels() Method               { return Method{idListModels} }
func SendAction() Method               { return Method{idSendAction} }
func PushPermissions() Method          { return Method{idPushPermissions} }
func SetSessionTitle() Method          { return Method{idSetTitle} }

// AttachSession is the read-only stream of one session's events. Call
// refuses it: Follow is the only sender, and it writes the session id alone.
func AttachSession() Method { return Method{idAttach} }

var labels = [methodCount + 1]string{"", "daemon-info", "list-sessions", "send-message", "interrupt-turn",
	"cancel-queued-turn", "watch-interactions", "respond-to-interaction", "create-session", "list-models",
	"send-action", "push-permissions", "set-title", "attach-session"}

func (m Method) valid() bool { return m.id >= 1 && m.id <= methodCount }

// String is a fixed label, not the daemon's name for the method.
func (m Method) String() string {
	if !m.valid() {
		return "invalid"
	}
	return labels[m.id]
}

// write reports whether the method changes something in the daemon; those
// get the longer timeout and are never retried.
func (m Method) write() bool {
	switch m.id {
	case idSendMessage, idInterrupt, idCancelQueued, idRespond, idCreateSession, idSendAction, idPushPermissions, idSetTitle:
		return true
	}
	return false
}

// Methods lists the thirteen methods.
func Methods() []Method {
	out := make([]Method, 0, methodCount)
	for id := uint8(1); id <= methodCount; id++ {
		out = append(out, Method{id})
	}
	return out
}

// Profile is what one Cursor version's daemon calls things.
type Profile struct {
	// Service is the full Connect service name, as in /<Service>/<method>.
	Service string
	// Methods maps each of the thirteen methods to its name in Service; the
	// names are distinct and all in Table.
	Methods map[Method]string
	// Table is the version's complete method list for Service.
	Table []string

	// Socket, InfoFile and PIDFile are file names in the daemon root: its
	// unix socket, its JSON record and its pid file.
	Socket   string
	InfoFile string
	PIDFile  string
	// PipePrefix starts the daemon's Windows pipe name, after \\.\pipe\.
	PipePrefix string
	// Info names the record's fields.
	Info InfoFields

	Handshake Handshake
	Interrupt InterruptFields
	Action    ActionFields
	Permit    PermitFields
	Title     TitleFields
	Attach    AttachFields
	// Created is the session id field of a CreateSession answer. A successful
	// call records that id. The daemon's answer message has no fields, so
	// when the answer omits Created the id recorded is the one this client
	// sent under the same name. An answer that sets Created without a
	// session id records nothing.
	Created string
}

// InfoFields names the fields of the daemon's JSON record.
type InfoFields struct {
	PID     string // the daemon's process id
	Start   string // when it started: whole-second UTC text, "Thu Dec 3 04:33:56 2026"
	Version string // the Cursor version that started it
}

// Handshake is the daemon-info request tether sends and the answer fields
// it checks.
type Handshake struct {
	RevisionField  string // request: the schema revision tether expects
	LocalLoopField string // request: the local loop setting tether expects
	Revision       string
	LocalLoop      bool

	RespRevision  string // answer: the daemon's schema revision
	RespPID       string // answer: the daemon's process id
	RespLocalLoop string // answer: its local loop setting; empty if not reported
}

// InterruptFields names the three fields of an interrupt request, the only
// ones the client ever sends for it, and the initiator value it always
// sends: tether only ever stops a turn for the user.
type InterruptFields struct {
	Session     string
	Turn        string
	InitiatedBy string
	UserStop    string // the InitiatedBy value for a user's stop
}

// ActionFields names SendAction. The client builds one user-message action
// from these names and always sends Now as the delivery. The daemon treats
// that as send-now: when its own send-now behavior is steer it injects the
// message and answers with Steered, and otherwise it stops the running turn.
// A caller cannot choose another action case or another delivery.
type ActionFields struct {
	Session   string
	Action    string // the action object
	User      string // its one key: the user-message case
	Message   string // the user message object inside that case
	Text      string
	MessageID string
	Delivery  string // the delivery field
	Now       string // the delivery value this client sends; not a field name
	Steered   string // the delivery value of a steer answer; not a field name
	Replace   string // the queued turn this send replaces, when one is named
	Requested string // the requested model, when the send names one
	Options   string
	OmitFiles string
	HostHooks string
}

// PermitFields names PushAgentHostSessionPermissions. The client builds one
// of three bodies the Agents window pushes, and no other: ask-every-time
// with no sandbox, ask-every-time inside the workspace sandbox, or
// unrestricted when the mode file says so. Allow and deny are the window's
// fixed MCP entries, not a caller-supplied list. A Shell rule is refused.
// Enum values are the proto names the daemon's JSON reader accepts.
// A short local name is ignored, the field stays unset, and an unset
// policy type is stored as workspace read-only.
type PermitFields struct {
	Session, Client, Permissions string
	Allow, Deny, Approval        string
	ReadBoundary                 string
	UserPolicy, PolicyType       string
	TeamPolicy                   string
	Network, NetDefault          string
	ExtraReads, OverrideReads    string
	Ask, Unrestricted            string
	InsecureNone                 string
	WorkspaceReadWrite           string
	BoundaryWorkspace            string // AgentReadBoundary proto name
	TeamBoundary                 string // SandboxPolicy read-boundary proto name
	NetDeny                      string
	NoneTool                     string
	ComputerDeny                 []string
	PendingAllow                 string
	Accepted                     string // response: the daemon took the push
}

// TitleFields names SetSessionTitle. The title is the first line of the
// prompt, already shortened by the caller.
type TitleFields struct {
	Session, Title string
}

// AttachFields names the read-only AttachSession request and the frames
// tether keeps. The request carries Session and, once an event id has been
// seen, Cursor. Cursor is a uint64. Event is that id on a frame. Started
// is the top-level turn-start event.
// A text delta is Update.Delta.Text. A turn end is Update.Ended, or the
// top-level Settled event. Tool and Partial are the interactionUpdate
// keys that start a tool call; their presence is a segment boundary even
// without a Progress layout. Failure names the settled object's error.
// An empty Failure means that error is not decoded. No other field is
// read or sent.
type AttachFields struct {
	Session  string
	Update   string
	Delta    string
	Text     string
	Ended    string
	Settled  string
	Tool     string
	Partial  string
	Event    string
	Cursor   string
	Started  string
	Progress ProgressFields
	Failure  FailureFields
}

// FailureFields names the turn-settled object and the error inside it.
// Title and Detail are server text: decoded so a caller can classify a
// failure, and not logged. An empty FailureFields decodes nothing.
type FailureFields struct {
	Turn, Outcome, Error             string
	Kind, Action, Connect, Retryable string
	Title, Detail                    string
}

// ErrBadProfile: the profile is incomplete or names a method outside the
// version's table.
var ErrBadProfile = errors.New("molten rpc: bad profile")

var (
	reService = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+$`)
	reMethod  = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,63}$`)
	reFile    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)
	reField   = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,63}$`)
	reTool    = regexp.MustCompile(`^Mcp\([^\n]{1,64}\)$`)
	reHost    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,79}$`)
)

const maxTable = 512

// Validate checks the profile: the method map has exactly the thirteen methods,
// each a distinct, well-formed name in Table, and every other name is set.
func (p *Profile) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrBadProfile}, a...)...)
	}
	if !reService.MatchString(p.Service) {
		return bad("service name")
	}
	if len(p.Table) == 0 || len(p.Table) > maxTable {
		return bad("method table size %d", len(p.Table))
	}
	table := make(map[string]bool, len(p.Table))
	for _, name := range p.Table {
		if !reMethod.MatchString(name) || table[name] {
			return bad("method table entry")
		}
		table[name] = true
	}
	if len(p.Methods) != methodCount {
		return bad("%d methods, want %d", len(p.Methods), methodCount)
	}
	seen := make(map[string]bool, methodCount)
	for m, name := range p.Methods {
		if !m.valid() {
			return bad("unknown method key")
		}
		if !reMethod.MatchString(name) {
			return bad("%s: method name", m)
		}
		if seen[name] {
			return bad("%s: name used twice", m)
		}
		seen[name] = true
		if !table[name] {
			return bad("%s: not in the method table", m)
		}
	}
	for _, f := range []struct{ what, v string }{
		{"socket", p.Socket}, {"info file", p.InfoFile}, {"pid file", p.PIDFile}, {"pipe prefix", p.PipePrefix},
	} {
		if !reFile.MatchString(f.v) || f.v == "." || f.v == ".." {
			return bad("%s", f.what)
		}
	}
	if p.Socket == p.InfoFile || p.Socket == p.PIDFile || p.InfoFile == p.PIDFile {
		return bad("file names collide")
	}
	fields := []struct{ what, v string }{
		{"info pid", p.Info.PID}, {"info start", p.Info.Start}, {"info version", p.Info.Version},
		{"handshake revision", p.Handshake.RevisionField}, {"handshake local loop", p.Handshake.LocalLoopField},
		{"answer revision", p.Handshake.RespRevision}, {"answer pid", p.Handshake.RespPID},
		{"interrupt session", p.Interrupt.Session}, {"interrupt turn", p.Interrupt.Turn},
		{"interrupt initiator", p.Interrupt.InitiatedBy},
		{"create session", p.Created},
	}
	if p.Handshake.RespLocalLoop != "" {
		fields = append(fields, struct{ what, v string }{"answer local loop", p.Handshake.RespLocalLoop})
	}
	for _, f := range fields {
		if !reField.MatchString(f.v) {
			return bad("%s field", f.what)
		}
	}
	if p.Handshake.Revision == "" || len(p.Handshake.Revision) > 64 {
		return bad("handshake revision")
	}
	in := p.Interrupt
	if in.Session == in.Turn || in.Session == in.InitiatedBy || in.Turn == in.InitiatedBy {
		return bad("interrupt fields collide")
	}
	if !reEnum.MatchString(in.UserStop) {
		return bad("interrupt user stop")
	}
	if err := p.validateAction(bad); err != nil {
		return err
	}
	if err := p.validatePermit(bad); err != nil {
		return err
	}
	if err := p.validateTitle(bad); err != nil {
		return err
	}
	if err := p.validateAttach(bad); err != nil {
		return err
	}
	return nil
}

func (p *Profile) validateAction(bad func(string, ...any) error) error {
	a := p.Action
	names := []struct{ what, v string }{
		{"action session", a.Session},
		{"action", a.Action},
		{"action user message", a.User},
		{"action message", a.Message},
		{"action text", a.Text},
		{"action message id", a.MessageID},
		{"action delivery", a.Delivery},
		{"action replace", a.Replace},
		{"action requested", a.Requested},
		{"action options", a.Options},
		{"action omit files", a.OmitFiles},
		{"action host hooks", a.HostHooks},
	}
	seen := map[string]bool{}
	for _, f := range names {
		if !reField.MatchString(f.v) {
			return bad("%s field", f.what)
		}
		if seen[f.v] {
			return bad("%s field collides", f.what)
		}
		seen[f.v] = true
	}
	if !reEnum.MatchString(a.Now) || !reEnum.MatchString(a.Steered) || a.Now == a.Steered {
		return bad("action delivery values")
	}
	return nil
}

func (p *Profile) validatePermit(bad func(string, ...any) error) error {
	f := p.Permit
	names := []struct{ what, v string }{
		{"permit session", f.Session},
		{"permit client", f.Client},
		{"permit permissions", f.Permissions},
		{"permit allow", f.Allow},
		{"permit deny", f.Deny},
		{"permit approval", f.Approval},
		{"permit read boundary", f.ReadBoundary},
		{"permit user policy", f.UserPolicy},
		{"permit policy type", f.PolicyType},
		{"permit team policy", f.TeamPolicy},
		{"permit network", f.Network},
		{"permit network default", f.NetDefault},
		{"permit extra reads", f.ExtraReads},
		{"permit override reads", f.OverrideReads},
		{"permit accepted", f.Accepted},
	}
	top := map[string]bool{}
	for _, n := range []string{f.Session, f.Client, f.Permissions} {
		if top[n] {
			return bad("permit request fields collide")
		}
		top[n] = true
	}
	obj := map[string]bool{}
	for _, n := range []string{f.Allow, f.Deny, f.Approval, f.ReadBoundary, f.UserPolicy, f.TeamPolicy} {
		if obj[n] {
			return bad("permit object fields collide")
		}
		obj[n] = true
	}
	for _, n := range names {
		if !reField.MatchString(n.v) {
			return bad("%s field", n.what)
		}
	}
	enums := []struct{ what, v string }{
		{"permit ask", f.Ask},
		{"permit unrestricted", f.Unrestricted},
		{"permit insecure", f.InsecureNone},
		{"permit readwrite", f.WorkspaceReadWrite},
		{"permit workspace boundary", f.BoundaryWorkspace},
		{"permit team boundary", f.TeamBoundary},
		{"permit network deny", f.NetDeny},
	}
	for _, n := range enums {
		if !reEnum.MatchString(n.v) {
			return bad("%s value", n.what)
		}
	}
	if f.Ask == f.Unrestricted || f.InsecureNone == f.WorkspaceReadWrite || f.BoundaryWorkspace == f.TeamBoundary {
		return bad("permit values collide")
	}
	if !reTool.MatchString(f.NoneTool) || hasShellRule(f.NoneTool) {
		return bad("permit none tool")
	}
	if len(f.ComputerDeny) == 0 || len(f.ComputerDeny) > 8 {
		return bad("permit computer deny")
	}
	seen := map[string]bool{f.NoneTool: true}
	for _, s := range f.ComputerDeny {
		if !reTool.MatchString(s) || hasShellRule(s) || seen[s] {
			return bad("permit computer deny")
		}
		seen[s] = true
	}
	if !reHost.MatchString(f.PendingAllow) {
		return bad("permit pending host")
	}
	return nil
}

func hasShellRule(s string) bool {
	return strings.Contains(s, "Shell(") || strings.Contains(s, "shell(")
}

func (p *Profile) validateTitle(bad func(string, ...any) error) error {
	f := p.Title
	if !reField.MatchString(f.Session) || !reField.MatchString(f.Title) || f.Session == f.Title {
		return bad("title fields")
	}
	return nil
}

func (p *Profile) validateAttach(bad func(string, ...any) error) error {
	f := p.Attach
	names := []struct{ what, v string }{
		{"attach session", f.Session},
		{"attach update", f.Update},
		{"attach delta", f.Delta},
		{"attach text", f.Text},
		{"attach ended", f.Ended},
		{"attach settled", f.Settled},
		{"attach tool", f.Tool},
		{"attach partial", f.Partial},
	}
	seen := map[string]bool{}
	for _, n := range names {
		if !reField.MatchString(n.v) {
			return bad("%s field", n.what)
		}
		if seen[n.v] {
			return bad("%s field collides", n.what)
		}
		seen[n.v] = true
	}
	if f.Event != "" || f.Cursor != "" || f.Started != "" {
		opt := []struct{ what, v string }{
			{"attach event", f.Event},
			{"attach cursor", f.Cursor},
			{"attach started", f.Started},
		}
		for _, n := range opt {
			if !reField.MatchString(n.v) {
				return bad("%s field", n.what)
			}
			if seen[n.v] {
				return bad("%s field collides", n.what)
			}
			seen[n.v] = true
		}
	}
	if err := f.Progress.validate(seen, bad); err != nil {
		return err
	}
	return p.validateFailure(bad)
}

func (p *Profile) validateFailure(bad func(string, ...any) error) error {
	s := p.Attach.Failure
	names := []struct{ what, v string }{
		{"settled turn", s.Turn},
		{"settled outcome", s.Outcome},
		{"settled error", s.Error},
		{"settled kind", s.Kind},
		{"settled action", s.Action},
		{"settled connect", s.Connect},
		{"settled retryable", s.Retryable},
		{"settled title", s.Title},
		{"settled detail", s.Detail},
	}
	anySet := false
	for _, n := range names {
		if n.v != "" {
			anySet = true
			break
		}
	}
	if !anySet {
		return nil
	}
	seen := map[string]bool{}
	for _, n := range names {
		if !reField.MatchString(n.v) {
			return bad("%s field", n.what)
		}
		if seen[n.v] {
			return bad("%s field collides", n.what)
		}
		seen[n.v] = true
	}
	return nil
}

// clone copies p so later changes to the caller's maps and slices do not
// reach a client built from it.
func (p *Profile) clone() Profile {
	c := *p
	c.Attach.Progress.Tools = maps.Clone(p.Attach.Progress.Tools)
	c.Methods = make(map[Method]string, len(p.Methods))
	for m, name := range p.Methods {
		c.Methods[m] = name
	}
	c.Table = append([]string(nil), p.Table...)
	c.Permit.ComputerDeny = append([]string(nil), p.Permit.ComputerDeny...)
	return c
}
