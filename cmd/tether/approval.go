package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/approval"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

const approvalUsage = `usage:
  tether approval status   setting (default/on/off), whether it gates, qualified device count
  tether approval on       turn gating on (no phone approval needed; without a phone, managed actions still run with a notice)
  tether approval off      turn gating off (needs a phone when a qualified device exists)
  tether approval list     pending and recent receipts
`

func cmdApproval(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, approvalUsage)
		return 2
	}
	const why = "the approval switch is of this computer's node only"
	verb, rest := args[0], args[1:]
	switch verb {
	case "status":
		c := newLocalCLIFlags("approval status", why, stderr)
		return cliRun("approval status", c, rest, stdout, stderr, noArgs(actionApprovalStatus, nil), printApprovalStatus)
	case "on", "off":
		c := newLocalCLIFlags("approval "+verb, why, stderr)
		on := verb == "on"
		return cliRun("approval "+verb, c, rest, stdout, stderr, noArgs(actionApprovalSet, map[string]any{"on": on}), printApprovalStatus)
	case "list":
		c := newLocalCLIFlags("approval list", why, stderr)
		return cliRun("approval list", c, rest, stdout, stderr, noArgs(actionApprovalList, nil), printApprovalList)
	}
	fmt.Fprint(stderr, approvalUsage)
	return 2
}

const (
	actionApprovalStatus = "approval.status"
	actionApprovalSet    = "approval.set"
	actionApprovalGet    = "approval.get"
	actionApprovalList   = "approval.list"
)

func printApprovalStatus(w io.Writer, res json.RawMessage) {
	var st struct {
		Setting   string `json:"setting"`
		Effective bool   `json:"effective"`
		Qualified int    `json:"qualified"`
		Pending   int    `json:"pending"`
		On        bool   `json:"on"`
	}
	_ = json.Unmarshal(res, &st)
	setting := st.Setting
	if setting == "" {
		setting = "off"
		if st.On {
			setting = "on"
		}
	}
	eff := "off"
	if st.Effective {
		eff = "on"
	}
	fmt.Fprintf(w, "approval %s (effective %s), %d qualified, %d pending\n", setting, eff, st.Qualified, st.Pending)
}

func printApprovalList(w io.Writer, res json.RawMessage) {
	var out struct {
		On       bool `json:"on"`
		Pending  int  `json:"pending"`
		Requests []struct {
			ID          string `json:"id"`
			Action      string `json:"action"`
			State       string `json:"state"`
			SummaryText string `json:"summary_text"`
			Expires     int64  `json:"expires"`
		} `json:"requests"`
	}
	_ = json.Unmarshal(res, &out)
	if len(out.Requests) == 0 {
		fmt.Fprintln(w, "no approval requests")
		return
	}
	for _, r := range out.Requests {
		fmt.Fprintf(w, "%s\t%s\t%s\n", r.ID, r.State, r.Action)
	}
}

type pendingApproval struct {
	ID          string `json:"pending_approval"`
	Expires     int64  `json:"expires"`
	SummaryText string `json:"summary_text"`
	ConfirmID   string `json:"confirm_id"`
}

func parsePending(res json.RawMessage) (pendingApproval, bool) {
	var p pendingApproval
	if json.Unmarshal(res, &p) != nil || p.ID == "" {
		return pendingApproval{}, false
	}
	return p, true
}

func writeApprovalNotice(w io.Writer, err error) {
	var pe *protocol.Error
	if errors.As(err, &pe) && approvalRefused(pe) {
		fmt.Fprintln(w, approval.AgentNotice)
	}
}

func writeAgentHostNotice(w io.Writer, action string, args any) {
	if approval.AgentHost() && managedCLIAction(action, args) {
		fmt.Fprintln(w, approval.AgentNotice)
	}
}

func managedCLIAction(action string, args any) bool {
	raw, err := json.Marshal(args)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	switch action {
	case "pair.issue", "devices.inherit", "share.create", "passkey.register", "passkey.add",
		"account.key", "account.computers.trust":
		return true
	case "devices.grant", "grants.set":
		var a struct {
			Add []string `json:"add"`
		}
		_ = json.Unmarshal(raw, &a)
		return len(a.Add) > 0
	case "approval.set":
		var a struct {
			On *bool `json:"on"`
		}
		_ = json.Unmarshal(raw, &a)
		return a.On != nil && !*a.On
	}
	return false
}

func approvalRefused(pe *protocol.Error) bool {
	if pe == nil {
		return false
	}
	if pe.Code == protocol.CodeUnavailable && strings.Contains(pe.Message, "no device can approve") {
		return true
	}
	return pe.Code == protocol.CodeUnauthorized && strings.Contains(pe.Message, "approval")
}

func localApprovalFetch(cfg config.Node) func(string, time.Duration) (json.RawMessage, error) {
	return func(id string, wait time.Duration) (json.RawMessage, error) {
		return callNodeWithin(cfg, actionApprovalGet, map[string]any{"id": id, "wait_ms": wait.Milliseconds()}, wait+5*time.Second)
	}
}

func writeResultNotice(w io.Writer, res json.RawMessage) {
	var n struct {
		Notice string `json:"approval_notice"`
	}
	if json.Unmarshal(res, &n) == nil && n.Notice != "" {
		fmt.Fprintln(w, n.Notice)
	}
}

func waitApproval(c cliCommon, cfg config.Node, stdout, stderr io.Writer, res json.RawMessage, fetch func(id string, wait time.Duration) (json.RawMessage, error)) (json.RawMessage, error) {
	p, ok := parsePending(res)
	if !ok {
		writeResultNotice(stderr, res)
		return res, nil
	}
	fmt.Fprintln(stderr, approval.AgentNotice)
	if !*c.asJSON && p.SummaryText != "" {
		fmt.Fprintln(stdout, p.SummaryText)
	}
	if c.noWait != nil && *c.noWait {
		return res, nil
	}
	deadline := time.UnixMilli(p.Expires)
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil, &protocol.Error{Code: protocol.CodeUnavailable, Message: "approval expired"}
		}
		if wait > 55*time.Second {
			wait = 55 * time.Second
		}
		got, err := fetch(p.ID, wait)
		if err != nil {
			return nil, err
		}
		var v struct {
			State  string          `json:"state"`
			Result json.RawMessage `json:"result"`
			Error  *protocol.Error `json:"error"`
		}
		if json.Unmarshal(got, &v) != nil {
			return nil, fmt.Errorf("unreadable approval")
		}
		switch v.State {
		case "pending":
			continue
		case "approved":
			if v.Error != nil && v.Error.Code != "" {
				return v.Result, v.Error
			}
			if len(v.Result) == 0 {
				return json.RawMessage(`{}`), nil
			}
			return v.Result, nil
		case "rejected":
			return nil, &protocol.Error{Code: protocol.CodeUnauthorized, Message: "approval rejected"}
		case "expired":
			return nil, &protocol.Error{Code: protocol.CodeUnavailable, Message: "approval expired"}
		default:
			return nil, &protocol.Error{Code: protocol.CodeUnavailable, Message: "approval " + v.State}
		}
	}
}
