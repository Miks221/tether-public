package node

// Sensitive-change approvals (internal/approval): when gating is effective,
// a fixed set of managed actions does not run on request. The node stores a
// pending request, submits a confirmation of source tether-auth, and
// replays the original call only after a qualified device approved that
// exact digest. Missing, unreadable or damaged approval.json is default:
// gate when a qualified device exists, otherwise run and attach
// approval_notice. Logs name ids, actions, devices and states; never
// summaries, codes, links or keys.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	appr "github.com/Miks221/tether-public/internal/approval"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionApprovalStatus = "approval.status"
	actionApprovalSet    = "approval.set"
	actionApprovalGet    = "approval.get"
	actionApprovalList   = "approval.list"
	actionAccountKey     = "account.key"
	maxApprovalWait      = 55 * time.Second
	errNoApprover        = "no device can approve: pair a phone over the relay first"
	authConfirmTitle     = "要你批准的改动"
	authConfirmDraft     = "批准"
)

type replayKey struct{}

var replayCtxKey = replayKey{}

type approvalGate struct {
	store *appr.Store
	mu    sync.Mutex
	mode  appr.Mode
}

func (n *Node) registerApproval() error {
	store, err := appr.Open(n.cfg.ApprovalsPath(), n.now)
	if err != nil {
		return err
	}
	mode, err := appr.LoadSwitch(n.cfg.ApprovalSwitchPath())
	if err != nil {
		n.log.Warn("approval.json unreadable; using default")
	}
	if mode == "" {
		mode = appr.ModeDefault
	}
	n.ap = &approvalGate{store: store, mode: mode}
	n.HandleLocal(actionApprovalStatus, n.approvalStatus)
	n.HandleLocal(actionApprovalSet, n.approvalSet)
	n.Handle(string(capability.ApprovalGet), n.approvalGet)
	n.HandleLocal(actionApprovalList, n.approvalList)
	return nil
}

func (g *approvalGate) modeLocked() appr.Mode {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mode == "" {
		return appr.ModeDefault
	}
	return g.mode
}

func (n *Node) approvalView() ApprovalStatus {
	if n.ap == nil {
		return ApprovalStatus{Setting: string(appr.ModeDefault)}
	}
	q := n.qualifiedCount()
	setting := n.ap.modeLocked()
	effective := setting != appr.ModeOff && q > 0
	return ApprovalStatus{
		Setting:   string(setting),
		Effective: effective,
		Qualified: q,
		Pending:   n.ap.store.PendingCount(),
		On:        effective,
	}
}

func (n *Node) gating() bool {
	if n.ap == nil {
		return false
	}
	return n.ap.modeLocked() != appr.ModeOff && n.hasQualifiedDevice()
}

func (n *Node) shouldHold(action string, args json.RawMessage) bool {
	if n.ap == nil || !managedAction(action, args) {
		return false
	}
	if action == actionApprovalSet && turnsOff(args) {
		return n.hasQualifiedDevice() // turning off with no phone must not lock the owner out
	}
	return n.gating()
}

func (n *Node) shouldNotice(action string, args json.RawMessage) bool {
	if n.ap == nil || n.hasQualifiedDevice() {
		return false
	}
	if n.ap.modeLocked() == appr.ModeOff {
		return false
	}
	if managedAction(action, args) {
		return true
	}
	return action == actionApprovalSet && turnsOn(args)
}

func turnsOn(args json.RawMessage) bool {
	var a struct {
		On *bool `json:"on"`
	}
	if json.Unmarshal(args, &a) != nil || a.On == nil {
		return false
	}
	return *a.On
}

func attachNotice(res any) any {
	if m, ok := res.(map[string]any); ok {
		if m == nil {
			m = map[string]any{}
		}
		m["approval_notice"] = appr.NoticeNoPhone
		return m
	}
	return noticedResult{v: res}
}

// noticedResult JSON-encodes v plus approval_notice without turning numbers
// into float64 in the in-process value (tests compare int64 fields).
type noticedResult struct{ v any }

func (n noticedResult) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(n.v)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || raw[0] != '{' {
		return json.Marshal(map[string]any{"result": json.RawMessage(raw), "approval_notice": appr.NoticeNoPhone})
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	b, err := json.Marshal(appr.NoticeNoPhone)
	if err != nil {
		return nil, err
	}
	m["approval_notice"] = b
	return json.Marshal(m)
}

func managedAction(action string, args json.RawMessage) bool {
	switch action {
	case "execution.set":
		var change executionChange
		return json.Unmarshal(args, &change) == nil && change.valid() && change.confirmed()
	case actionPairIssue, actionDevicesInherit, "share.create", string(capability.PasskeyRegister),
		actionPasskeyAdd, actionAccountKey, actionComputersTrust:
		return true
	case actionDevicesGrant, actionGrantsSet:
		return grantAdds(args)
	case actionApprovalSet:
		return turnsOff(args)
	}
	return false
}

func grantAdds(args json.RawMessage) bool {
	var a struct {
		Add []string `json:"add"`
	}
	if json.Unmarshal(args, &a) != nil {
		return false
	}
	return len(a.Add) > 0
}

func turnsOff(args json.RawMessage) bool {
	var a struct {
		On *bool `json:"on"`
	}
	if json.Unmarshal(args, &a) != nil || a.On == nil {
		return false
	}
	return !*a.On
}

func (n *Node) holdApproval(ctx context.Context, c Caller, action string, args json.RawMessage) (any, error) {
	if !n.hasQualifiedDevice() {
		r, _ := n.route(action)
		if r.fn == nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, errNoApprover)
		}
		res, err := r.fn(ctx, c, args)
		if err == nil {
			return attachNotice(res), nil
		}
		return res, err
	}
	id, err := appr.NewID()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "approval unavailable")
	}
	entry := c.Entry
	if entry == "" {
		entry = "local"
	}
	digest, err := appr.Digest(id, action, args, c.Remote, c.Device, entry)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "args")
	}
	sum, target := n.approvalSummary(action, args)
	rec := appr.Record{
		ID: id, Action: action, Target: target, Summary: sum, Entry: entry,
		Digest: digest, ConfirmID: appr.ConfirmID(id, digest),
		Args:         append(json.RawMessage(nil), args...),
		CallerRemote: c.Remote, CallerDevice: c.Device, CallerEntry: entry,
	}
	got, err := n.ap.store.Add(rec)
	if errors.Is(err, appr.ErrFull) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "too many pending approvals")
	}
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "approval store unavailable")
	}
	text := appr.Render(sum)
	_, _, err = n.cf.store.Submit(confirm.Input{
		ID: got.ConfirmID, Source: sourceAuth, Title: authConfirmTitle,
		Summary: text, Body: text, Draft: authConfirmDraft, Editable: false,
		ExpiresIn: appr.TTLSeconds,
	})
	if err != nil {
		_ = n.ap.store.Drop(got.ID)
		n.log.Info("approval confirm failed", "id", got.ID, "action", action)
		return nil, confirmError(err)
	}
	n.ensureReadme()
	n.log.Info("approval pending", "id", got.ID, "action", action, "entry", entry)
	return map[string]any{
		"pending_approval": got.ID,
		"expires":          got.Expires,
		"summary_text":     text,
		"confirm_id":       got.ConfirmID,
	}, nil
}

func (n *Node) approvalSummary(action string, args json.RawMessage) (map[string]string, string) {
	s := map[string]string{"action": action}
	target := ""
	switch action {
	case "execution.set":
		var change executionChange
		if json.Unmarshal(args, &change) == nil && change.valid() {
			s["host"], s["mode"] = change.Host, change.Mode
		}
	case actionDevicesGrant:
		var a struct {
			ID  string   `json:"id"`
			Add []string `json:"add"`
		}
		_ = json.Unmarshal(args, &a)
		if deviceIDPattern.MatchString(a.ID) {
			target, s["target"] = a.ID, a.ID
		}
		s["add"] = appr.JoinKnown(a.Add, knownGrantName)
	case actionDevicesInherit, actionComputersTrust:
		var a struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(args, &a)
		if deviceIDPattern.MatchString(a.ID) {
			target, s["target"] = a.ID, a.ID
		}
	case actionGrantsSet:
		var a struct {
			Add []string `json:"add"`
		}
		_ = json.Unmarshal(args, &a)
		s["add"] = appr.JoinKnown(a.Add, knownGrantName)
	case "share.create":
		var a struct {
			Host         string `json:"host"`
			Conversation string `json:"conversation"`
			History      any    `json:"history"`
			Mode         string `json:"mode"`
			Expires      string `json:"expires"`
		}
		_ = json.Unmarshal(args, &a)
		if hostOK(a.Host) {
			s["host"] = strings.TrimSpace(a.Host)
		}
		if validConv(a.Conversation) {
			target, s["conversation"] = a.Conversation, a.Conversation
		}
		switch a.Mode {
		case "send", "approve", "read", "":
			if a.Mode == "" {
				s["mode"] = "read"
			} else {
				s["mode"] = a.Mode
			}
		}
		s["history"] = shareHistoryLabel(a.History)
		s["expires"] = shareExpiresLabel(a.Expires)
	}
	return s, target
}

func knownGrantName(name string) bool {
	return name == string(capability.Any) || capability.Known(capability.Action(name))
}

func hostOK(h string) bool {
	switch strings.TrimSpace(h) {
	case "", "cursor", "codex", "kiro", "dsh", "antigravity":
		return true
	}
	return false
}

func shareHistoryLabel(v any) string {
	switch x := v.(type) {
	case string:
		switch x {
		case "10", "30", "50", "all", "none", "":
			if x == "" {
				return "30"
			}
			return x
		}
	case float64:
		n := int(x)
		if n >= 1 && n <= 10000 && float64(n) == x {
			return strconv.Itoa(n)
		}
	}
	return "30"
}

func shareExpiresLabel(s string) string {
	switch strings.TrimSpace(s) {
	case "1h", "24h", "7d", "never", "":
		if s == "" {
			return "24h"
		}
		return strings.TrimSpace(s)
	}
	return "24h"
}

func (n *Node) approvalStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	return n.approvalView(), nil
}

func (n *Node) approvalSet(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		On *bool `json:"on"`
	}
	if err := decodeArgs(args, &a); err != nil || a.On == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "approval.set takes {on}")
	}
	on := *a.On
	if err := appr.SaveSwitch(n.cfg.ApprovalSwitchPath(), on); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "approval switch not saved")
	}
	mode := appr.ModeOff
	if on {
		mode = appr.ModeOn
	}
	n.ap.mu.Lock()
	n.ap.mode = mode
	n.ap.mu.Unlock()
	if on {
		n.ensureReadme()
	}
	n.log.Info("approval switch", "on", on)
	return n.approvalView(), nil
}

func (n *Node) ensureReadme() {
	if n.ap == nil {
		return
	}
	if err := appr.WriteReadme(n.cfg.ApprovalReadmePath()); err != nil {
		n.log.Warn("approval readme not written")
	}
}

func (n *Node) mayReadApproval(c Caller, r appr.Record) bool {
	if !c.Remote {
		return true
	}
	return r.CallerRemote && c.Device != "" && r.CallerDevice == c.Device
}

func (n *Node) approvalGet(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		WaitMS int64  `json:"wait_ms"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	r, err := n.ap.store.Get(a.ID)
	if errors.Is(err, appr.ErrNotFound) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such approval")
	}
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "approval store unavailable")
	}
	if !n.mayReadApproval(c, r) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such approval")
	}
	if a.WaitMS < 0 {
		a.WaitMS = 0
	}
	if a.WaitMS > maxApprovalWait.Milliseconds() {
		a.WaitMS = maxApprovalWait.Milliseconds()
	}
	wait := time.Duration(a.WaitMS) * time.Millisecond
	if wait > 0 && r.State == appr.Pending {
		r, err = n.ap.store.Wait(ctx, a.ID, wait)
		if errors.Is(err, appr.ErrNotFound) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such approval")
		}
		if err != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "approval store unavailable")
		}
		if !n.mayReadApproval(c, r) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such approval")
		}
	}
	return appr.ViewOf(r), nil
}

func (n *Node) approvalList(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	list := n.ap.store.List()
	out := make([]appr.View, 0, len(list))
	for _, r := range list {
		out = append(out, appr.ViewOf(r))
	}
	st := n.approvalView()
	return map[string]any{"requests": out, "pending": st.Pending, "setting": st.Setting, "effective": st.Effective, "qualified": st.Qualified, "on": st.On}, nil
}

func (n *Node) authConfirmSettled(r confirm.Request) {
	if r.Source != sourceAuth || n.ap == nil {
		return
	}
	id, digest, ok := appr.ParseConfirmID(r.ID)
	if !ok {
		n.log.Info("approval confirm ignored", "id", r.ID, "reason", "bad_confirm_id")
		return
	}
	rec, err := n.ap.store.Get(id)
	if err != nil || rec.State != appr.Pending {
		return
	}
	by := ""
	if r.Answer != nil {
		by = r.Answer.Device
	}
	switch r.State {
	case confirm.Rejected, confirm.Expired, confirm.Withdrawn:
		state := r.State
		if r.State == confirm.Withdrawn {
			state = appr.Rejected
		}
		_, _ = n.ap.store.Settle(id, state, by, nil, "", "")
		n.log.Info("approval settled", "id", id, "action", rec.Action, "state", state, "device", by)
	case confirm.Approved:
		if !n.deviceQualified(n.rem.roster.Get(by)) {
			n.log.Info("approval refused", "id", id, "action", rec.Action, "reason", "answerer_not_qualified", "device", by)
			_, _ = n.ap.store.Settle(id, appr.Rejected, by, nil, protocol.CodeUnauthorized, "the answering device is not qualified")
			return
		}
		n.runApproved(rec, digest, by)
	default:
		_, _ = n.ap.store.Settle(id, appr.Rejected, by, nil, protocol.CodeUnauthorized, "unexpected confirmation result")
		n.log.Info("approval settled", "id", id, "action", rec.Action, "state", appr.Rejected, "device", by)
	}
}

func (n *Node) runApproved(rec appr.Record, confirmDigest, by string) {
	if rec.Expires > 0 && n.now().UnixMilli() >= rec.Expires {
		n.log.Info("approval refused", "id", rec.ID, "action", rec.Action, "reason", "expired")
		_, _ = n.ap.store.Settle(rec.ID, appr.Expired, by, nil, "", "")
		return
	}
	recomputed, err := appr.Digest(rec.ID, rec.Action, rec.Args, rec.CallerRemote, rec.CallerDevice, rec.CallerEntry)
	if err != nil || recomputed != rec.Digest || confirmDigest != rec.Digest {
		n.log.Info("approval refused", "id", rec.ID, "action", rec.Action, "reason", "digest_mismatch")
		_, _ = n.ap.store.Settle(rec.ID, appr.Rejected, by, nil, protocol.CodeUnauthorized, "approval digest mismatch")
		return
	}
	if rec.CallerRemote {
		d := n.rem.roster.Get(rec.CallerDevice)
		if d == nil {
			n.log.Info("approval refused", "id", rec.ID, "action", rec.Action, "reason", "caller_revoked", "device", rec.CallerDevice)
			_, _ = n.ap.store.Settle(rec.ID, appr.Rejected, by, nil, protocol.CodeUnauthorized, "the requesting device is no longer paired")
			return
		}
		rt, _ := n.route(rec.Action)
		if !rt.localOnly && !d.Has(capability.Action(rec.Action)) {
			n.log.Info("approval refused", "id", rec.ID, "action", rec.Action, "reason", "caller_unauthorized", "device", rec.CallerDevice)
			_, _ = n.ap.store.Settle(rec.ID, appr.Rejected, by, nil, protocol.CodeUnauthorized, "the requesting device is no longer granted this action")
			return
		}
	}
	c := Caller{Remote: rec.CallerRemote, Device: rec.CallerDevice, Entry: rec.CallerEntry}
	n.beginBusy()
	res, runErr := n.Do(context.WithValue(n.ctx, replayCtxKey, true), c, rec.Action, rec.Args)
	n.endBusy()
	var raw json.RawMessage
	if runErr == nil {
		raw, _ = json.Marshal(res)
	}
	code, msg := "", ""
	var pe *protocol.Error
	if errors.As(runErr, &pe) {
		code, msg = pe.Code, pe.Message
	} else if runErr != nil {
		code, msg = protocol.CodeInternal, "the approved action failed"
	}
	_, _ = n.ap.store.Settle(rec.ID, appr.Approved, by, raw, code, msg)
	n.log.Info("approval settled", "id", rec.ID, "action", rec.Action, "state", appr.Approved, "device", by)
}

func (n *Node) sweepApprovals() {
	if n.ap == nil {
		return
	}
	for _, r := range n.ap.store.Sweep() {
		if r.ConfirmID != "" && n.cf != nil {
			_, _ = n.cf.store.Withdraw(r.ConfirmID)
		}
		n.log.Info("approval settled", "id", r.ID, "action", r.Action, "state", appr.Expired)
	}
}
