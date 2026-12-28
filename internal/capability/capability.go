// Package capability is the single authorization point of a node: the device
// roster (allow list with per-device grants), replay protection and the fixed
// verification order roster → signature → time window → nonce → capability.
//
// Every failure is reported to the caller as ErrUnauthorized; the specific
// reason is returned separately for local logging only and must never be sent
// to the client.
package capability

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Action is one whitelisted operation a client may request.
type Action string

// Slice 1 actions. Anything not listed here is rejected before dispatch.
const (
	ConversationsList   Action = "conversations.list"
	ConversationRead    Action = "conversation.read"
	ConversationImage   Action = "conversation.image"
	ConversationPreview Action = "conversation.preview"
	// ConversationAttach uploads a picture, in chunks, that this same device
	// then names in a send or a new conversation of one host. On by default.
	ConversationAttach    Action = "conversation.attach"
	ConversationSubscribe Action = "conversation.subscribe"
	ConversationSend      Action = "conversation.send"
	ConversationNew       Action = "conversation.new"
	ConversationOpen      Action = "conversation.open"
	QueueList             Action = "queue.list"
	QueuePrioritize       Action = "queue.prioritize"
	QueueMove             Action = "queue.move"
	QueueCancel           Action = "queue.cancel"
	QueueEdit             Action = "queue.edit"
	// QueueResume releases a stop hold and tries the head now. It is on by
	// default and covered by "*": the same tier as the other queue actions,
	// not one of ByNameOnly. It does not answer a question or an approval.
	QueueResume        Action = "queue.resume"
	AgentContinue      Action = "agent.continue"
	InterruptHandle    Action = "interrupt.handle"
	ApprovalAnswer     Action = "approval.answer"
	CursorDismiss      Action = "cursor.dismiss"
	CursorStatus       Action = "cursor.status"
	CursorRestart      Action = "cursor.restart"
	CodexRestart       Action = "codex.restart"
	KiroRestart        Action = "kiro.restart"
	DSHRestart         Action = "dsh.restart"
	AntigravityRestart Action = "antigravity.restart"
	CursorOpen         Action = "cursor.open"
	CursorModels       Action = "cursor.models"       // the model picker of the conversation in front
	CursorModelSelect  Action = "cursor.model.select" // pick a model there (never one that needs Max Mode)
	CursorAskRespond   Action = "cursor.ask.respond"  // answer or skip a question a Cursor agent waits on
	CursorPatch        Action = "cursor.patch"        // off by default: verify or apply the bridge patch of the Cursor install
	// CursorPatchFeature turns one built-in patch feature on or off. It is
	// granted by name only (ByNameOnly): Any does not cover it, and it is
	// not in the default set. cursor.patch cannot flip a feature.
	CursorPatchFeature Action = "cursor.patch.feature"
	// CursorSubagentsSet turns on or off offering subagents every non-Max
	// variant of the models switched on in Cursor's settings. Off by
	// default: fast variants cost more. Reading it is policy.get.
	CursorSubagentsSet Action = "cursor.subagents.set"
	// In a Molten agents window: answer an interaction the agent waits on
	// other than a question (a command to run, an MCP form, ...), and stop
	// the turn it runs. Granted by name only (ByNameOnly).
	CursorInteractionRespond Action = "cursor.interaction.respond"
	CursorInterrupt          Action = "cursor.conversation.interrupt"
	// The computer's auto-resume switch: when a Cursor conversation stops,
	// press Cursor's own Resume, else send 继续, the way agent.continue does
	// on request; and skip a question left unanswered.
	PolicyGet Action = "policy.get"
	PolicySet Action = "policy.set"
	// How much of Cursor, Kiro, Antigravity, Codex or DSH is left. The
	// answer is a sanitized report; tokens never leave the node.
	UsageGet      Action = "usage.get"
	FSFind        Action = "fs.find"        // off by default: read-only file search inside configured roots
	FSDirectories Action = "fs.directories" // off by default: names of local directories accessible to this user
	// The Codex desktop app, apart from Cursor's conversations.
	CodexStatus             Action = "codex.status"
	CodexConversationsList  Action = "codex.conversations.list"
	CodexConversationRead   Action = "codex.conversation.read"
	CodexConversationSend   Action = "codex.conversation.send"
	CodexContinue           Action = "codex.conversation.continue" // an empty turn after one stopped midway, like the app's Resume
	CodexConversationNew    Action = "codex.conversation.new"      // off by default: the first turn runs in tether's own app-server; its approvals go to the phone
	CodexInterrupt          Action = "codex.conversation.interrupt"
	CodexInteractionRespond Action = "codex.interaction.respond" // off by default: answers Codex's approval requests
	CodexOpen               Action = "codex.open"                // a new conversation draft in a folder in the desktop app
	CodexModels             Action = "codex.models"
	// Kiro's agent (Agent Focus), through tether's bridge extension in Kiro.
	KiroStatus             Action = "kiro.status"
	KiroConversationsList  Action = "kiro.conversations.list"
	KiroConversationRead   Action = "kiro.conversation.read"
	KiroConversationSend   Action = "kiro.conversation.send"
	KiroConversationNew    Action = "kiro.conversation.new" // off by default: starts a conversation in a project Agent Focus has open
	KiroInterrupt          Action = "kiro.conversation.interrupt"
	KiroInteractionRespond Action = "kiro.interaction.respond" // off by default: answers Kiro's approval requests and questions
	KiroOpen               Action = "kiro.open"                // off by default: opens a folder in Kiro (which may start the folder's MCP servers)
	KiroModels             Action = "kiro.models"
	// DSH (DeepSeek Harness desktop shells), through tether's bridge in the profile.
	DSHStatus             Action = "dsh.status"
	DSHConversationsList  Action = "dsh.conversations.list"
	DSHConversationRead   Action = "dsh.conversation.read"
	DSHConversationSend   Action = "dsh.conversation.send"
	DSHConversationNew    Action = "dsh.conversation.new" // off by default: starts a session in a folder
	DSHInterrupt          Action = "dsh.conversation.interrupt"
	DSHInteractionRespond Action = "dsh.interaction.respond" // off by default: answers a DSH question
	DSHModels             Action = "dsh.models"
	// Antigravity (Google's agent IDE), through its local language_server hub.
	AntigravityStatus             Action = "antigravity.status"
	AntigravityConversationsList  Action = "antigravity.conversations.list"
	AntigravityConversationRead   Action = "antigravity.conversation.read"
	AntigravityConversationSend   Action = "antigravity.conversation.send"
	AntigravityConversationNew    Action = "antigravity.conversation.new" // off by default
	AntigravityInterrupt          Action = "antigravity.conversation.interrupt"
	AntigravityInteractionRespond Action = "antigravity.interaction.respond" // off by default
	AntigravityModels             Action = "antigravity.models"

	ClaudeStatus             Action = "claude.status"
	ClaudeConversationsList  Action = "claude.conversations.list"
	ClaudeConversationRead   Action = "claude.conversation.read"
	ClaudeConversationSend   Action = "claude.conversation.send"
	ClaudeConversationNew    Action = "claude.conversation.new"
	ClaudeInterrupt          Action = "claude.conversation.interrupt"
	ClaudeInteractionRespond Action = "claude.interaction.respond"
	ClaudeModels             Action = "claude.models"
	// ClientMetrics: the page reports how long its last open took (numbers)
	// and fixed words only), once per load; the node keeps it for `tether loads`.
	ClientMetrics Action = "client.metrics"

	// Confirmation requests a local program handed the node (confirm.submit is
	// local only), and the Web Push registration that announces them.
	ConfirmList   Action = "confirm.list"
	ConfirmRead   Action = "confirm.read"
	ConfirmAnswer Action = "confirm.answer" // off by default: answering is what lets the program act
	// Read-only notices (notice.submit is local only, and not a grant).
	NoticeList      Action = "notice.list"
	NoticeRead      Action = "notice.read"
	PushConfig      Action = "push.config"
	PushSubscribe   Action = "push.subscribe"
	PushUnsubscribe Action = "push.unsubscribe"
	// ApprovalGet is the result of a managed action this same device asked
	// to run (pending_approval). On by default. A device cannot read
	// another device's request; share links live in that result.
	ApprovalGet Action = "approval.get"
	// PasskeyRegister registers a passkey that can then approve new devices
	// over the relay. Off by default: it outlives the device that registers it.
	PasskeyRegister Action = "passkey.register"
	// Conversation shares: the owner creates, lists and revokes them (not in
	// the default set; Any covers them). Guests call the four share.* actions
	// of their share only; those are never grants (GuestOnly).
	ShareCreate    Action = "share.create"
	ShareList      Action = "share.list"
	ShareRevoke    Action = "share.revoke"
	ShareInfo      Action = "share.info"
	ShareRead      Action = "share.read"
	ShareSubscribe Action = "share.subscribe"
	ShareSend      Action = "share.send"
	// The shared account pool. The list is token-free. A switch signs this
	// computer in as a pool entry. Capture copies this computer's current
	// sign-in into the pool and returns no token. Token signs this computer
	// in with a Cursor session the caller supplies and keeps that session in
	// the pool. Paste classifies pasted text for one of the four apps and is
	// not granted by default. Switch, capture, token and paste are off by default.
	AccountList    Action = "account.list"
	AccountSwitch  Action = "account.switch"
	AccountCapture Action = "account.capture"
	AccountToken   Action = "account.token"
	AccountPaste   Action = "account.paste"
	// AccountLogin hands the caller a Cursor login link; once the owner
	// approves it in a browser, this computer switches to that account
	// (the session is new, nothing is signed out). On by default.
	AccountLogin Action = "account.login"
	// AccountComputers lists the computers of this node's account roster
	// (ids, keys, names, relay hosts), so a page that paired one finds the
	// others; on by default.
	AccountComputers Action = "account.computers"
	// Plugins: the list and a device's own jobs are on by default. A plugin
	// action is not a constant here; it is registered on the dynamic table
	// while that plugin is installed and enabled, and never for risk "spend".
	PluginList Action = "plugin.list"
	PluginJob  Action = "plugin.job"
	// Self-update. Check is on by default. Apply and the automatic switch
	// are not: a device that holds them can install the signed release and
	// restart this computer.
	NodeUpdateCheck Action = "node.update.check"
	NodeUpdateApply Action = "node.update.apply"
	NodeUpdateAuto  Action = "node.update.auto"
	// The devices page. List, unpair (this device only) and rename (this
	// device's own name only) are on by default. Revoke removes some other
	// device and is not. Rename is not an approval-gated action: it does
	// not change what the device may do.
	DeviceList   Action = "device.list"
	DeviceUnpair Action = "device.unpair"
	DeviceRename Action = "device.rename"
	DeviceRevoke Action = "device.revoke"
	// Slice 2 actions exist in the enum so grants can be prepared, but no handler is wired yet.
	ModelAsk Action = "model.ask"
	// ReplySuggest asks the configured model for a few next messages in a
	// conversation the device can already read. On by default. Not a guest action.
	ReplySuggest Action = "reply.suggest"
)

// Any is a grant, not an action: a device that holds it may ask for every
// action the node knows except GuestOnly and ByNameOnly, the actions
// of plugins and whatever a later version adds included, unless that
// version puts it in ByNameOnly. No request can name it (it is
// not Known), and no device gets it by pairing: it is granted on the
// node's computer, like every grant outside DefaultSet. What a node
// refuses whoever asks (a plugin's spend actions, the local-only actions,
// the guest-only share actions) stays refused.
const Any Action = "*"

// All lists every known action in a stable order.
var All = []Action{
	ConversationsList, ConversationRead, ConversationImage, ConversationPreview, ConversationAttach, ConversationSubscribe, ConversationSend, ConversationNew, ConversationOpen,
	QueueList, QueuePrioritize, QueueMove, QueueCancel, QueueEdit, QueueResume,
	AgentContinue, InterruptHandle, ApprovalAnswer,
	CursorDismiss, CursorStatus, CursorRestart, CursorOpen, CursorModels, CursorModelSelect, CursorAskRespond, CursorPatch, CursorPatchFeature, CursorSubagentsSet,
	CursorInteractionRespond, CursorInterrupt,
	CodexRestart, KiroRestart, DSHRestart, AntigravityRestart,
	PolicyGet, PolicySet, UsageGet,
	FSFind, FSDirectories,
	CodexStatus, CodexConversationsList, CodexConversationRead, CodexConversationSend, CodexContinue, CodexConversationNew, CodexInterrupt, CodexInteractionRespond, CodexOpen, CodexModels,
	KiroStatus, KiroConversationsList, KiroConversationRead, KiroConversationSend, KiroConversationNew, KiroInterrupt, KiroInteractionRespond, KiroOpen, KiroModels,
	DSHStatus, DSHConversationsList, DSHConversationRead, DSHConversationSend, DSHConversationNew, DSHInterrupt, DSHInteractionRespond, DSHModels,
	AntigravityStatus, AntigravityConversationsList, AntigravityConversationRead, AntigravityConversationSend, AntigravityConversationNew, AntigravityInterrupt, AntigravityInteractionRespond, AntigravityModels,
	ClaudeStatus, ClaudeConversationsList, ClaudeConversationRead, ClaudeConversationSend, ClaudeConversationNew, ClaudeInterrupt, ClaudeInteractionRespond, ClaudeModels,
	ClientMetrics,
	ConfirmList, ConfirmRead, NoticeList, NoticeRead, ConfirmAnswer, PushConfig, PushSubscribe, PushUnsubscribe, ApprovalGet, PasskeyRegister,
	AccountList, AccountSwitch, AccountCapture, AccountToken, AccountPaste, AccountLogin, AccountComputers,
	PluginList, PluginJob,
	NodeUpdateCheck, NodeUpdateApply, NodeUpdateAuto,
	DeviceList, DeviceUnpair, DeviceRename, DeviceRevoke,
	ModelAsk,
	ReplySuggest,
	ShareCreate, ShareList, ShareRevoke, ShareInfo, ShareRead, ShareSubscribe, ShareSend,
}

// Known reports whether a is a static action or a dynamic plugin action
// currently registered. Static names win, so a plugin cannot shadow one.
func Known(a Action) bool {
	if knownStatic(a) {
		return true
	}
	if !IsDynamic(a) {
		return false
	}
	dynamicMu.RLock()
	_, ok := dynamicSet[a]
	dynamicMu.RUnlock()
	return ok
}

// Grantable reports whether a can be written into a device's grants: a
// known action that is not GuestOnly, or Any.
func Grantable(a Action) bool { return a == Any || (Known(a) && !guestOnly(a)) }

// GuestOnly lists the actions a share guest may call and a paired device
// never may: they are Known so the node can dispatch them, never grants,
// and Any does not cover them.
var GuestOnly = []Action{ShareInfo, ShareRead, ShareSubscribe, ShareSend}

func guestOnly(a Action) bool { return slices.Contains(GuestOnly, a) }

func knownStatic(a Action) bool {
	for _, k := range All {
		if k == a {
			return true
		}
	}
	return false
}

// DeviceOnly lists the actions the account grants never cover, Any
// included: a device that may use one is granted it by name, or holds Any
// itself, on the node's computer. Registering a passkey outlives the device
// that does it and approves new devices from then on.
var DeviceOnly = []Action{PasskeyRegister}

func deviceOnly(a Action) bool { return slices.Contains(DeviceOnly, a) }

// ByNameOnly lists the actions Any never covers, a device's own or the
// account's (so not the account grants of a missing file either): a
// device holds one only where its name is written, in its own grants or in
// the account grants. Off by default. Roster.Inherit keeps them.
var ByNameOnly = []Action{CursorInteractionRespond, CursorInterrupt, CursorPatchFeature, CodexRestart, KiroRestart, DSHRestart, AntigravityRestart, ClaudeConversationNew, ClaudeConversationSend, ClaudeInteractionRespond, ClaudeInterrupt}

func byNameOnly(a Action) bool { return slices.Contains(ByNameOnly, a) }

// ErrDeviceOnly: an account grant names an action of DeviceOnly.
var ErrDeviceOnly = errors.New("capability: granted per device only")

// AccountGrants is what every device that inherits (Device.Inherit) may ask
// for: the actions of Grants, or every action but those of ByNameOnly when
// Grants holds Any, less those of Except and DeviceOnly. They live in
// account-grants.json beside devices.json; a missing file is Any.
type AccountGrants struct {
	Grants []Action `json:"grants"`
	Except []Action `json:"except,omitempty"`
}

// DefaultAccount is the account grants of a node whose file is missing.
func DefaultAccount() AccountGrants { return AccountGrants{Grants: []Action{Any}} }

// Covers reports whether the account grants allow a.
func (g AccountGrants) Covers(a Action) bool {
	if a == Any || deviceOnly(a) || guestOnly(a) || slices.Contains(g.Except, a) {
		return false
	}
	return slices.Contains(g.Grants, a) || (!byNameOnly(a) && slices.Contains(g.Grants, Any))
}

func (g AccountGrants) sorted() AccountGrants {
	out := AccountGrants{Grants: sortedActions(g.Grants), Except: sortedActions(g.Except)}
	if len(out.Except) == 0 {
		out.Except = nil
	}
	return out
}

func sortedActions(list []Action) []Action {
	s := Set{}
	for _, a := range list {
		s[a] = true
	}
	return s.Sorted()
}

// Set is a device's grant set.
type Set map[Action]bool

// DefaultSet is what a freshly paired device gets: every slice-1 action except
// ByNameOnly, fs.find, fs.directories, cursor.patch, cursor.subagents.set, codex.conversation.new,
// kiro.conversation.new, kiro.interaction.respond, kiro.open, codex.interaction.respond,
// dsh.conversation.new, dsh.interaction.respond,
// antigravity.conversation.new, antigravity.interaction.respond,
// confirm.answer, passkey.register, account.switch, account.capture,
// account.token, account.paste, node.update.apply, node.update.auto,
// device.revoke, plus plugin.list, plugin.job and approval.get, and nothing
// from later slices. Dynamic plugin actions are never included. Extra grants
// are explicit: tether devices grant on the node's computer.
func DefaultSet() Set {
	s := Set{}
	for _, a := range All {
		switch a {
		case ConversationPreview:
			continue
		case FSFind, FSDirectories, CursorPatch, CursorSubagentsSet, CodexConversationNew, CodexInteractionRespond, KiroConversationNew, KiroInteractionRespond, KiroOpen, DSHConversationNew, DSHInteractionRespond, AntigravityConversationNew, AntigravityInteractionRespond, ConfirmAnswer, PasskeyRegister, ModelAsk, AccountSwitch, AccountCapture, AccountToken, AccountPaste, ShareCreate, ShareList, ShareRevoke, NodeUpdateApply, NodeUpdateAuto, DeviceRevoke:
			continue
		}
		if guestOnly(a) || byNameOnly(a) {
			continue
		}
		s[a] = true
	}
	return s
}

// Sorted returns the granted actions in stable order (for files and display).
func (s Set) Sorted() []Action {
	out := make([]Action, 0, len(s))
	for a, ok := range s {
		if ok {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Device is one roster entry. A device that inherits holds the account
// grants, the actions of Grants on top of them and none of Denied; one that
// does not (every device paired before the account grants) holds Grants and
// nothing else.
type Device struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	PublicKey string    `json:"public_key"` // base64, see identity.EncodePublic
	Grants    []Action  `json:"grants"`
	Inherit   bool      `json:"inherit,omitempty"`
	Denied    []Action  `json:"denied,omitempty"`
	PairedAt  time.Time `json:"paired_at"`
	// KeyStorage is how the device said it keeps its private key when it
	// paired over the relay: KeyNonExportable or KeyExportable; "" for a
	// device paired over the tailnet, which never says.
	KeyStorage string `json:"key_storage,omitempty"`
	// Kind is phone or cli, as the device said when it paired. Empty on a
	// device paired before that field: phone is then derived from a
	// non-exportable key, and everything else stays cli.
	Kind string `json:"kind,omitempty"`
	// Source is SourceAccount for a device this node took from the account
	// roster (paired on another computer of the pool); "" for one paired here.
	Source  string            `json:"source,omitempty"`
	pub     ed25519.PublicKey // decoded lazily
	account AccountGrants     // the roster's, set when the entry is read
}

// How a device keeps its private key (D9), as it says when it pairs.
const (
	KeyNonExportable = "non-exportable" // a WebCrypto key the page cannot read
	KeyExportable    = "exportable"     // a key in storage the page or a file holds
)

// What a device is, as it said when it paired. KindPhone is a phone or a
// browser; KindCLI is a command-line client.
const (
	KindPhone = "phone"
	KindCLI   = "cli"
)

// ErrWeakKey: a device key of small order or not encoded canonically.
var ErrWeakKey = errors.New("capability: device key is of small order or not canonical")

func (d *Device) key() (ed25519.PublicKey, error) {
	if d.pub != nil {
		return d.pub, nil
	}
	pub, err := identity.DecodePublic(d.PublicKey)
	if err != nil {
		return nil, err
	}
	d.pub = pub
	return pub, nil
}

// Has reports whether the device holds the grant for a: a itself, or Any
// (not for ByNameOnly), and for a device that inherits also the account
// grants. Denied wins.
func (d *Device) Has(a Action) bool {
	if guestOnly(a) {
		return false
	}
	if d.Inherit && slices.Contains(d.Denied, a) {
		return false
	}
	for _, g := range d.Grants {
		if g == a || (g == Any && !byNameOnly(a)) {
			return true
		}
	}
	return d.Inherit && d.account.Covers(a)
}

func (d *Device) grants() Set {
	s := Set{}
	for _, a := range d.Grants {
		s[a] = true
	}
	return s
}

// Roster is the allow list, persisted as a JSON file, with the account
// grants beside it (AccountFile). Revocation is deletion: both files are
// read again whenever the modification time or size of either changes, so
// an entry removed by hand (or by `tether devices revoke`) stops working
// with the next request. A file that cannot be read or parsed fails closed:
// no device is known until it is fixed, and nothing is written over it.
type Roster struct {
	mu      sync.Mutex
	path    string
	devices map[string]*Device
	account AccountGrants
	stamp   string // version of the files devices came from; "" = read them again
	err     error  // why the files cannot be used; every lookup fails while set
}

// AccountFile is the name of the account grants beside devices.json.
const AccountFile = "account-grants.json"

func (r *Roster) accountPath() string { return filepath.Join(filepath.Dir(r.path), AccountFile) }

// ErrNoDevice: Revoke of an id the roster does not hold.
var ErrNoDevice = errors.New("capability: no such device")

// LoadRoster reads path (missing file = empty roster). A file that cannot be
// used is an error here, so a node does not start on a broken roster.
func LoadRoster(path string) (*Roster, error) {
	r := &Roster{path: path, devices: map[string]*Device{}, account: DefaultAccount()}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, r.err
	}
	return r, nil
}

// refreshLocked re-reads the file when its modification time or size
// changed since the last read. Whatever goes wrong leaves no device known.
func (r *Roster) refreshLocked() {
	if r.path == "" {
		return
	}
	stamp, err := rosterStamp(r.path)
	acctStamp, acctErr := rosterStamp(r.accountPath())
	if err == nil && acctErr == nil && stamp+"|"+acctStamp == r.stamp {
		return
	}
	r.devices, r.err, r.stamp = map[string]*Device{}, nil, ""
	if err == nil {
		err = acctErr
	}
	if err != nil {
		r.err = err // stat failed: try again on the next lookup
		return
	}
	account := DefaultAccount()
	if acctStamp != stampMissing {
		raw, err := os.ReadFile(r.accountPath())
		if err != nil {
			r.err = err
			return
		}
		if account, err = parseAccount(r.accountPath(), raw); err != nil {
			r.err, r.stamp = err, stamp+"|"+acctStamp // until either file changes
			return
		}
	}
	r.account = account
	if stamp == stampMissing {
		r.stamp = stamp + "|" + acctStamp
		return
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		r.err = err // replaced or locked while reading: try again on the next lookup
		return
	}
	r.stamp = stamp + "|" + acctStamp // a parse failure stays until a file changes
	if r.devices, r.err = parseRoster(r.path, raw); r.err != nil {
		r.devices = map[string]*Device{}
		return
	}
	for _, d := range r.devices {
		d.account = account
	}
}

// parseAccount reads account-grants.json (blank = DefaultAccount). Any
// cannot be an exception, and no action of DeviceOnly can be granted there.
func parseAccount(path string, raw []byte) (AccountGrants, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(raw)) == 0 {
		return DefaultAccount(), nil
	}
	var g AccountGrants
	if err := json.Unmarshal(raw, &g); err != nil {
		return AccountGrants{}, fmt.Errorf("capability: account grants %s: %w", path, err)
	}
	if slices.Contains(g.Except, Any) {
		return AccountGrants{}, fmt.Errorf("capability: account grants %s: %q cannot be an exception", path, Any)
	}
	for _, a := range g.Grants {
		if deviceOnly(a) {
			return AccountGrants{}, fmt.Errorf("capability: account grants %s: %s is granted per device only", path, a)
		}
	}
	return g.sorted(), nil
}

const stampMissing = "-"

// rosterStamp names one version of the file: modification time and size.
func rosterStamp(path string) (string, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return stampMissing, nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", fi.ModTime().UnixNano(), fi.Size()), nil
}

// parseRoster reads the file's JSON (blank = no devices). Every entry must
// carry a key whose derived id is the entry's id.
func parseRoster(path string, raw []byte) (map[string]*Device, error) {
	devices := map[string]*Device{}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // editors that save UTF-8 with a BOM
	if len(bytes.TrimSpace(raw)) == 0 {
		return devices, nil
	}
	var list []*Device
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("capability: roster %s: %w", path, err)
	}
	for _, d := range list {
		if d == nil || d.ID == "" || d.PublicKey == "" {
			return nil, fmt.Errorf("capability: roster %s: entry without id or key", path)
		}
		pub, err := d.key()
		if err != nil || identity.DeviceID(pub) != d.ID {
			return nil, fmt.Errorf("capability: roster %s: entry %s key does not match id", path, d.ID)
		}
		devices[d.ID] = d
	}
	return devices, nil
}

// Add enrols pub with grants and persists. The device id is derived from the
// key so an entry can never claim another device's identity. The file is
// read first, so an entry deleted by hand is not written back. A weak key
// (identity.WeakKey) is refused with ErrWeakKey.
func (r *Roster) Add(name string, pub ed25519.PublicKey, grants Set, now time.Time) (*Device, error) {
	return r.AddStored(name, pub, grants, "", now)
}

// AddStored is Add for a device that said how it keeps its key: storage
// is KeyNonExportable, KeyExportable or "".
func (r *Roster) AddStored(name string, pub ed25519.PublicKey, grants Set, storage string, now time.Time) (*Device, error) {
	return r.add(&Device{Name: name, Grants: grants.Sorted(), KeyStorage: storage}, pub, now)
}

// AddInheriting enrols pub as a device that holds the account grants
// (Device.Inherit) and nothing else of its own: what a device that pairs
// gets. storage is as for AddStored.
func (r *Roster) AddInheriting(name string, pub ed25519.PublicKey, storage string, now time.Time) (*Device, error) {
	return r.add(&Device{Name: name, Grants: []Action{}, Inherit: true, KeyStorage: storage}, pub, now)
}

// AddPaired is AddInheriting for a device that also said what it is.
// kind is KindPhone, KindCLI or "".
func (r *Roster) AddPaired(name string, pub ed25519.PublicKey, storage, kind string, now time.Time) (*Device, error) {
	if kind != "" && kind != KindPhone && kind != KindCLI {
		return nil, fmt.Errorf("capability: unknown device kind %q", kind)
	}
	return r.add(&Device{Name: name, Grants: []Action{}, Inherit: true, KeyStorage: storage, Kind: kind}, pub, now)
}

// SourceAccount marks a device taken from the account roster.
const SourceAccount = "account"

// ErrPresent: AddFromAccount of a device the roster holds already.
var ErrPresent = errors.New("capability: device already in the roster")

// AddFromAccount enrols a device of the account roster as one that holds
// the account grants, marked SourceAccount. A device the file holds already
// is left as it is (ErrPresent): its own grants stay.
func (r *Roster) AddFromAccount(name string, pub ed25519.PublicKey, storage string, now time.Time) (*Device, error) {
	return r.addLocked(&Device{Name: name, Grants: []Action{}, Inherit: true, KeyStorage: storage, Source: SourceAccount}, pub, now, true)
}

func (r *Roster) add(d *Device, pub ed25519.PublicKey, now time.Time) (*Device, error) {
	return r.addLocked(d, pub, now, false)
}

func (r *Roster) addLocked(d *Device, pub ed25519.PublicKey, now time.Time, keep bool) (*Device, error) {
	if len(pub) != ed25519.PublicKeySize || identity.WeakKey(pub) {
		return nil, ErrWeakKey
	}
	if d.KeyStorage != "" && d.KeyStorage != KeyNonExportable && d.KeyStorage != KeyExportable {
		return nil, fmt.Errorf("capability: unknown key storage %q", d.KeyStorage)
	}
	if d.Kind != "" && d.Kind != KindPhone && d.Kind != KindCLI {
		return nil, fmt.Errorf("capability: unknown device kind %q", d.Kind)
	}
	d.ID, d.PublicKey, d.PairedAt, d.pub = identity.DeviceID(pub), identity.EncodePublic(pub), now.UTC(), pub
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	if keep && r.devices[d.ID] != nil {
		return nil, ErrPresent
	}
	d.account = r.account
	r.devices[d.ID] = d
	return d, r.saveLocked()
}

// Revoke removes a device from the file; ErrNoDevice when it is not there.
func (r *Roster) Revoke(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	if r.devices[id] == nil {
		return ErrNoDevice
	}
	delete(r.devices, id)
	return r.saveLocked()
}

// RevokeAdopted removes a device the account roster added (Source
// account); false when the file does not hold one by that id.
func (r *Roster) RevokeAdopted(id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return false, fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	d := r.devices[id]
	if d == nil || d.Source != SourceAccount {
		return false, nil
	}
	delete(r.devices, id)
	return true, r.saveLocked()
}

// ErrUnknownAction: a grant change names an action that is not in All.
var ErrUnknownAction = errors.New("capability: unknown action")

// SetGrants adds and removes grants of one device and persists; removal
// wins when an action is in both. Every action must be Grantable: Known,
// or Any. Any is a grant of its own: adding it leaves the others as they
// are, and removing it leaves the device with those; an action of
// ByNameOnly is written by name even next to Any. On a device that
// inherits, an added action the account grants do not cover goes into its
// Grants (one of ByNameOnly always does, so that taking it out of the
// account later leaves this device's own grant), and a removed one they do
// cover into its Denied; adding takes it
// out of Denied again. The file is read first, so a device deleted by hand
// stays deleted (ErrNoDevice).
func (r *Roster) SetGrants(id string, add, remove []Action) (*Device, error) {
	for _, a := range append(append([]Action{}, add...), remove...) {
		if !Grantable(a) {
			return nil, fmt.Errorf("%w %q", ErrUnknownAction, a)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	d := r.devices[id]
	if d == nil {
		return nil, ErrNoDevice
	}
	s := d.grants()
	denied := Set{}
	for _, a := range d.Denied {
		denied[a] = true
	}
	for _, a := range add {
		delete(denied, a)
		if !d.Inherit || !r.account.Covers(a) || byNameOnly(a) {
			s[a] = true
		}
	}
	for _, a := range remove {
		delete(s, a)
		if d.Inherit && a != Any && r.account.Covers(a) {
			denied[a] = true
		}
	}
	next := *d
	next.Grants = s.Sorted()
	next.Denied = nil
	if d.Inherit && len(denied) > 0 {
		next.Denied = denied.Sorted()
	}
	r.devices[id] = &next
	if err := r.saveLocked(); err != nil {
		r.devices[id] = d
		return nil, err
	}
	return &next, nil
}

// Inherit moves a device onto the account grants: from then on it holds
// them and, of its own grants, Any, DeviceOnly and ByNameOnly (granted to
// this device by name, which the account's Any never gives); nothing is
// denied.
func (r *Roster) Inherit(id string) (*Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	d := r.devices[id]
	if d == nil {
		return nil, ErrNoDevice
	}
	keep := Set{}
	for _, a := range d.Grants {
		if a == Any || deviceOnly(a) || byNameOnly(a) {
			keep[a] = true
		}
	}
	next := *d
	next.Inherit, next.Grants, next.Denied = true, keep.Sorted(), nil
	r.devices[id] = &next
	if err := r.saveLocked(); err != nil {
		r.devices[id] = d
		return nil, err
	}
	return &next, nil
}

// Rename sets one device's name and persists. An unchanged name does not
// write the file. The file is read first, so a device deleted by hand stays
// deleted (ErrNoDevice).
func (r *Roster) Rename(id, name string) (*Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, fmt.Errorf("capability: devices file left unchanged: %w", r.err)
	}
	d := r.devices[id]
	if d == nil {
		return nil, ErrNoDevice
	}
	if d.Name == name {
		copied := *d
		return &copied, nil
	}
	next := *d
	next.Name = name
	r.devices[id] = &next
	if err := r.saveLocked(); err != nil {
		r.devices[id] = d
		return nil, err
	}
	return &next, nil
}

// Account returns the account grants, or why the files cannot be used.
func (r *Roster) Account() (AccountGrants, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return AccountGrants{}, r.err
	}
	return r.account.sorted(), nil
}

// SetAccount adds and removes account grants and persists them; removal
// wins when an action is in both. Every action must be Grantable and none
// of DeviceOnly (ErrDeviceOnly). Adding an action takes it out of Except
// and into Grants; removing one takes it out of Grants and, when Any still
// covers it (never an action of ByNameOnly), into Except. Removing Any
// leaves the named grants.
func (r *Roster) SetAccount(add, remove []Action) (AccountGrants, error) {
	for _, a := range append(append([]Action{}, add...), remove...) {
		if !Grantable(a) {
			return AccountGrants{}, fmt.Errorf("%w %q", ErrUnknownAction, a)
		}
		if deviceOnly(a) {
			return AccountGrants{}, fmt.Errorf("%w: %s", ErrDeviceOnly, a)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return AccountGrants{}, fmt.Errorf("capability: account grants left unchanged: %w", r.err)
	}
	g := r.account.sorted()
	grants, except := Set{}, Set{}
	for _, a := range g.Grants {
		grants[a] = true
	}
	for _, a := range g.Except {
		except[a] = true
	}
	for _, a := range add {
		delete(except, a)
		grants[a] = true
	}
	for _, a := range remove {
		delete(grants, a)
		if a != Any && grants[Any] && !byNameOnly(a) {
			except[a] = true
		}
	}
	next := AccountGrants{Grants: grants.Sorted(), Except: except.Sorted()}.sorted()
	if r.path == "" {
		r.account = next
		for _, d := range r.devices {
			copied := *d
			copied.account = next
			r.devices[d.ID] = &copied
		}
		return next, nil
	}
	body, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return AccountGrants{}, err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return AccountGrants{}, err
	}
	tmp := r.accountPath() + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return AccountGrants{}, err
	}
	if err := os.Rename(tmp, r.accountPath()); err != nil {
		return AccountGrants{}, err
	}
	r.stamp = "" // the next lookup reads both files and hands every entry the new grants
	return next, nil
}

// Get returns the device or nil (also nil while the file cannot be used).
func (r *Roster) Get(id string) *Device {
	d, _ := r.lookup(id)
	return d
}

// lookup returns the device, or the reason the roster cannot be used.
func (r *Roster) lookup(id string) (*Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, r.err
	}
	return r.devices[id], nil
}

// List returns all devices sorted by id (none while the file cannot be used).
func (r *Roster) List() []*Device {
	list, _ := r.Devices()
	return list
}

// Devices returns all devices sorted by id, or why the file cannot be used.
func (r *Roster) Devices() ([]*Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
	if r.err != nil {
		return nil, r.err
	}
	return r.sortedLocked(), nil
}

func (r *Roster) sortedLocked() []*Device {
	out := make([]*Device, 0, len(r.devices))
	for _, d := range r.devices {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *Roster) saveLocked() error {
	if r.path == "" {
		return nil
	}
	// read the file back on the next lookup: the written version is what
	// counts, and an edit right after this one is not mistaken for it
	r.stamp = ""
	body, err := json.MarshalIndent(r.sortedLocked(), "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// NonceStore remembers nonces seen inside the time window. It keeps them in
// memory and appends to a file so a node restart does not reopen the window.
type NonceStore struct {
	mu   sync.Mutex
	ttl  time.Duration
	path string
	seen map[string]time.Time // nonce -> expiry
}

// NewNonceStore loads the persisted nonces that are still inside ttl.
// An empty path keeps the store memory-only.
func NewNonceStore(path string, ttl time.Duration, now time.Time) (*NonceStore, error) {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	s := &NonceStore{ttl: ttl, path: path, seen: map[string]time.Time{}}
	if path == "" {
		return s, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		nonce, expText, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok {
			continue
		}
		exp, err := time.Parse(time.RFC3339Nano, expText)
		if err == nil && now.Before(exp) {
			s.seen[nonce] = exp
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// a full disk must not keep the node from starting: the old file still
	// holds every live nonce, and expired lines are skipped on the next load
	_ = s.compact()
	return s, nil
}

// Remember records nonce; it returns false when the nonce was already seen.
func (s *NonceStore) Remember(nonce string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, exp := range s.seen {
		if !now.Before(exp) {
			delete(s.seen, n)
		}
	}
	if _, dup := s.seen[nonce]; dup {
		return false, nil
	}
	exp := now.Add(s.ttl)
	s.seen[nonce] = exp
	if s.path == "" {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return true, err
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return true, err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %s\n", nonce, exp.UTC().Format(time.RFC3339Nano))
	return true, err
}

// compact rewrites the file with only the live nonces.
func (s *NonceStore) compact() error {
	var b strings.Builder
	for n, exp := range s.seen {
		fmt.Fprintf(&b, "%s %s\n", n, exp.UTC().Format(time.RFC3339Nano))
	}
	return fsutil.WriteFileAtomic(s.path, []byte(b.String()), 0o600)
}

// ErrUnauthorized is the only error a client ever sees from Verify.
var ErrUnauthorized = errors.New("unauthorized")

// Verifier runs the fixed check order against incoming requests.
type Verifier struct {
	Roster *Roster
	Nonces *NonceStore
	Node   string        // id of the node it guards; a request must be signed for it
	Window time.Duration // accepted |now - ts|; default 2 minutes
	Now    func() time.Time
	// Guests looks up a share guest when the roster has no device of that
	// id. share is the share it joined; pub nil means unknown.
	Guests func(id string) (share string, pub ed25519.PublicKey)
}

// Verify is Check without the share id: existing callers and tests keep
// this shape. A guest may only pass for GuestOnly actions.
func (v *Verifier) Verify(req protocol.Request) (reason string, err error) {
	_, reason, err = v.Check(req)
	return reason, err
}

// Check is Verify and, for a share guest, the share they joined.
func (v *Verifier) Check(req protocol.Request) (share, reason string, err error) {
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	window := v.Window
	if window <= 0 {
		window = 2 * time.Minute
	}
	if e := req.Validate(); e != nil {
		return "", "malformed: " + e.Error(), ErrUnauthorized
	}
	dev, e := v.Roster.lookup(req.Device)
	if e != nil {
		return "", "roster-unreadable", ErrUnauthorized
	}
	var pub ed25519.PublicKey
	var guestShare string
	if dev == nil {
		if v.Guests != nil {
			guestShare, pub = v.Guests(req.Device)
		}
		if len(pub) == 0 {
			return "", "unknown-device", ErrUnauthorized
		}
	} else {
		pub, e = dev.key()
		if e != nil {
			return "", "bad-roster-key", ErrUnauthorized
		}
	}
	// the signed bytes are rebuilt with this node's own id: a request signed
	// for another node does not verify, whatever node it names
	mine := req
	mine.Node = v.Node
	sig, e := base64.StdEncoding.DecodeString(req.Sig)
	if e != nil || req.Node != v.Node || !identity.Verify(pub, mine.SigningBytes(), sig) {
		return "", "bad-signature", ErrUnauthorized
	}
	ts := time.UnixMilli(req.TS)
	if d := now().Sub(ts); d > window || d < -window {
		return "", "stale", ErrUnauthorized
	}
	nonce := req.Device + ":" + req.Nonce
	if guestShare != "" {
		nonce = "g:" + nonce
	}
	// a nonce the file could not take is still held in memory, which guards
	// against replay until the node restarts; a full disk refuses nothing
	fresh, _ := v.Nonces.Remember(nonce, now())
	if !fresh {
		return "", "replay", ErrUnauthorized
	}
	action := Action(req.Action)
	if !Known(action) {
		return "", "unknown-action", ErrUnauthorized
	}
	if guestShare != "" {
		if !guestOnly(action) {
			return "", "not-granted", ErrUnauthorized
		}
		return guestShare, "", nil
	}
	if !dev.Has(action) {
		return "", "not-granted", ErrUnauthorized
	}
	return "", "", nil
}

// Sign fills node, ts, nonce, device and sig of req using id, for the node
// whose id is node. Clients and tests use it so the signing rule lives in
// exactly one place.
func Sign(req *protocol.Request, id *identity.Identity, node string, now time.Time, nonce string) {
	req.Kind = protocol.KindReq
	req.V = protocol.Version
	req.Node = node
	req.TS = now.UnixMilli()
	req.Nonce = nonce
	req.Device = id.ID()
	req.Sig = base64.StdEncoding.EncodeToString(id.Sign(req.SigningBytes()))
}
