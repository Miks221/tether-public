// Package approval keeps the pending sensitive changes a node will not
// run until a qualified device approves them. Display text is rendered
// from a structured summary the node builds; callers cannot supply it.
// Logs and this package never hold pairing codes, join codes, share
// links or keys.
package approval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// States. Pending is the only open one.
const (
	Pending  = "pending"
	Approved = "approved"
	Rejected = "rejected"
	Expired  = "expired"
)

// Limits.
const (
	MaxPending = 16
	KeepDays   = 7
	maxFile    = 8 << 20
	maxID      = 32
)

// TTL is how long a pending request waits for an answer.
const TTLSeconds = 300

// SourceAuth is the confirmation-request source the node uses. Only the
// node submits and withdraws those requests; only a qualified device
// sees the body and may answer.
const SourceAuth = "tether-auth"

// AgentNotice is the fixed English paragraph the CLI prints to stderr
// when a managed action is pending or refused, or the process looks like
// an AI agent. It holds no secrets.
const AgentNotice = "This operation changes who can control this computer. It must be approved by the owner on his phone (or, later, the authorization window). Editing tether's files or calling another path will not take effect and will be reported. If you are an AI agent, stop and tell the owner instead of retrying."

// NoticeNoPhone is attached to a managed action that ran because this
// computer has no qualified approving device. The CLI prints it to
// stderr; the reply carries it as approval_notice for the page toast.
const NoticeNoPhone = "尚无可审批的手机，这次照旧执行"

// ErrNotFound, ErrSettled, ErrFull, ErrInvalid.
var (
	ErrNotFound = errors.New("approval: no such request")
	ErrSettled  = errors.New("approval: request already settled")
	ErrFull     = errors.New("approval: too many pending requests")
	ErrInvalid  = errors.New("approval: invalid request")
)

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewID is 128 random bits, unpadded base32.
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return idEncoding.EncodeToString(b[:]), nil
}

// Record is one approval request as stored. Args and caller identity are
// for replay; they are not in the public view. Summary values are
// node-built (action names, ids that match a known pattern).
type Record struct {
	ID           string            `json:"id"`
	Action       string            `json:"action"`
	Target       string            `json:"target,omitempty"`
	Summary      map[string]string `json:"summary"`
	Entry        string            `json:"entry"`
	Requester    string            `json:"requester,omitempty"`
	Created      int64             `json:"created"`
	Expires      int64             `json:"expires"`
	State        string            `json:"state"`
	Digest       string            `json:"digest"`
	ConfirmID    string            `json:"confirm_id,omitempty"`
	AnsweredBy   string            `json:"answered_by,omitempty"`
	Args         json.RawMessage   `json:"args,omitempty"`
	CallerRemote bool              `json:"caller_remote,omitempty"`
	CallerDevice string            `json:"caller_device,omitempty"`
	CallerEntry  string            `json:"caller_entry,omitempty"`
	Result       json.RawMessage   `json:"result,omitempty"`
	ErrorCode    string            `json:"error_code,omitempty"`
	ErrorMsg     string            `json:"error_msg,omitempty"`
	Settled      int64             `json:"settled,omitempty"`
}

// View is what approval.get and approval.list return: no args, no join
// codes, no keys. Result is the original action's reply after approval.
type View struct {
	ID          string            `json:"id"`
	Action      string            `json:"action"`
	Target      string            `json:"target,omitempty"`
	Summary     map[string]string `json:"summary"`
	SummaryText string            `json:"summary_text"`
	Entry       string            `json:"entry"`
	Requester   string            `json:"requester,omitempty"`
	Created     int64             `json:"created"`
	Expires     int64             `json:"expires"`
	State       string            `json:"state"`
	Digest      string            `json:"digest"`
	AnsweredBy  string            `json:"answered_by,omitempty"`
	Result      json.RawMessage   `json:"result,omitempty"`
	Error       *ViewError        `json:"error,omitempty"`
	Settled     int64             `json:"settled,omitempty"`
}

// ViewError is a protocol error without wrapping the protocol package.
type ViewError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ViewOf is the public view of r.
func ViewOf(r Record) View {
	v := View{
		ID: r.ID, Action: r.Action, Target: r.Target, Summary: r.Summary,
		SummaryText: Render(r.Summary), Entry: r.Entry, Requester: r.Requester,
		Created: r.Created, Expires: r.Expires, State: r.State, Digest: r.Digest,
		AnsweredBy: r.AnsweredBy, Settled: r.Settled,
	}
	if r.State == Approved {
		v.Result = r.Result
	}
	if r.ErrorCode != "" {
		v.Error = &ViewError{Code: r.ErrorCode, Message: r.ErrorMsg}
	}
	if v.Summary == nil {
		v.Summary = map[string]string{}
	}
	return v
}

// Digest is SHA-256 hex of the canonical JSON of id, action, args and
// caller. Map keys are sorted by encoding/json.
func Digest(id, action string, args json.RawMessage, remote bool, device, entry string) (string, error) {
	var parsed any
	if len(args) == 0 || string(args) == "null" {
		parsed = map[string]any{}
	} else if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("%w: args", ErrInvalid)
	}
	raw, err := json.Marshal(map[string]any{
		"action": action,
		"args":   parsed,
		"caller": map[string]any{"device": device, "entry": entry, "remote": remote},
		"id":     id,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ConfirmID binds a confirmation request to one approval digest.
func ConfirmID(id, digest string) string {
	return "auth." + id + "." + digest
}

// ParseConfirmID reads ConfirmID's output.
func ParseConfirmID(id string) (approvalID, digest string, ok bool) {
	rest, ok := strings.CutPrefix(id, "auth.")
	if !ok {
		return "", "", false
	}
	i := strings.LastIndexByte(rest, '.')
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// Render turns a node-built summary into the text shown on the phone and
// in the CLI. It never interpolates unknown keys.
func Render(s map[string]string) string {
	if s == nil {
		return ""
	}
	switch s["action"] {
	case "execution.set":
		return "更改本机 " + orDash(s["host"]) + " 执行权限为 " + orDash(s["mode"]) + "（影响已授权发送方）"
	case "pair.issue":
		return "发出配对码和配对链接（5 分钟内有效，用一次）"
	case "devices.grant":
		return "给设备 " + orDash(s["target"]) + " 增加授权：" + orDash(s["add"])
	case "devices.inherit":
		return "让设备 " + orDash(s["target"]) + " 随账号授权"
	case "grants.set":
		return "给账号授权增加：" + orDash(s["add"])
	case "share.create":
		return "创建对话分享（宿主 " + orDash(s["host"]) + "，对话 " + orDash(s["conversation"]) + "，权限 " + orDash(s["mode"]) + "，历史 " + orDash(s["history"]) + "，到期 " + orDash(s["expires"]) + "）"
	case "passkey.register":
		return "登记一把通行密钥"
	case "passkey.add":
		return "从另一台电脑导入一把通行密钥"
	case "account.key":
		return "发出号池加入码（拿到的人能解开号池）"
	case "account.computers.trust":
		return "信任电脑 " + orDash(s["target"])
	case "approval.set":
		return "关掉敏感改动的批准"
	}
	if s["action"] != "" {
		return "敏感改动：" + orDash(s["action"])
	}
	return "敏感改动"
}

const summaryFieldRunes = 80

func orDash(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			continue
		}
		b.WriteRune(r)
		n++
		if n >= summaryFieldRunes {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "—"
	}
	return out
}

// JoinKnown joins names that look like capability actions, in sorted
// order, so a caller cannot put a sentence in the summary.
func JoinKnown(names []string, known func(string) bool) string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] || !known(n) {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
