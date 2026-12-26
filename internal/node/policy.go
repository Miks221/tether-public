package node

// The auto-resume switch of this computer ("自动续跑"): with it on, a Cursor
// conversation that stops mid-turn or on an error Cursor can recover from is
// resumed (autoresume.go). A question left unanswered is left alone by
// default (question_wait "0", the same as Cursor waiting); a positive wait
// skips it once the time is up. Off, the default for the switch, leaves
// everything as it was. The switch is runtime state in policy.json in the
// config directory (0600), written only by policy.set; a file that cannot be
// read counts as off. node.toml keeps the limits. The same file keeps
// origin_fallback: how long a card handed to the agent conversation that
// started its conversation waits before the phone is pushed
// (origin_deliver.go), 10 minutes unless set.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	eventPolicyChanged  = "policy.changed"
	defaultQuestionWait = time.Duration(0) // never skip; Cursor keeps waiting
	minQuestionWait     = time.Minute
	maxQuestionWait     = 24 * time.Hour

	defaultOriginFallback = 10 * time.Minute
	minOriginFallback     = time.Minute
	maxOriginFallback     = time.Hour
)

// policyFile is policy.json.
type policyFile struct {
	AutoResume   bool   `json:"auto_resume"`
	QuestionWait string `json:"question_wait"`
	// CursorSubagentVariants is the subagent models switch (subagents.go).
	CursorSubagentVariants bool `json:"cursor_subagent_variants,omitempty"`
	// OriginFallback is left out while it is the default.
	OriginFallback string `json:"origin_fallback,omitempty"`
}

// PolicyStatus is what policy.get, policy.set and cursor.status say of the
// switch. QuestionWait is a duration ("10m"); "0" never skips a question.
type PolicyStatus struct {
	AutoResume    bool   `json:"auto_resume"`
	QuestionWait  string `json:"question_wait"`
	Recoveries24h int    `json:"recoveries_24h"` // automatic actions in the last 24 hours, since the node started
	// CursorSubagentVariants: the subagent models switch (subagents.go),
	// changed only by cursor.subagents.set.
	CursorSubagentVariants bool `json:"cursor_subagent_variants"`
	// OriginFallback is a duration from 1m to 60m ("10m").
	OriginFallback string `json:"origin_fallback"`
}

func (n *Node) registerPolicy() {
	n.Handle(string(capability.PolicyGet), n.policyGet)
	n.Handle(string(capability.PolicySet), n.policySet)
	n.registerSubagents()
}

// loadPolicy reads policy.json; missing means the defaults, unreadable off.
func (n *Node) loadPolicy() {
	raw, err := os.ReadFile(n.cfg.PolicyPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f policyFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	wait := defaultQuestionWait
	if err == nil && f.QuestionWait != "" {
		wait, err = parseQuestionWait(f.QuestionWait)
	}
	if err != nil {
		n.log.Warn("policy.json unreadable; auto-resume stays off")
		return
	}
	n.ar.mu.Lock()
	n.ar.on, n.ar.wait = f.AutoResume, wait
	n.ar.mu.Unlock()
	n.sub.mu.Lock()
	n.sub.on = f.CursorSubagentVariants
	n.sub.mu.Unlock()
	if f.OriginFallback != "" {
		d, err := parseOriginFallback(f.OriginFallback)
		if err != nil {
			n.log.Warn("policy.json: origin_fallback unreadable; the default applies")
			return
		}
		n.setOriginFallback(d)
	}
}

// parseOriginFallback takes a duration from 1m to 60m.
func parseOriginFallback(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d < minOriginFallback || d > maxOriginFallback {
		return 0, fmt.Errorf("origin_fallback is a duration from 1m to 60m, such as 10m")
	}
	return d, nil
}

// originFallback is how long a card handed to an origin waits for an answer
// before the phone is pushed.
func (n *Node) originFallback() time.Duration {
	n.orr.mu.Lock()
	defer n.orr.mu.Unlock()
	if n.orr.fallback == 0 {
		return defaultOriginFallback
	}
	return n.orr.fallback
}

func (n *Node) setOriginFallback(d time.Duration) {
	n.orr.mu.Lock()
	n.orr.fallback = d
	n.orr.mu.Unlock()
}

// originFallbackField is origin_fallback as policy.json keeps it: nothing
// for the default.
func (n *Node) originFallbackField() string {
	if d := n.originFallback(); d != defaultOriginFallback {
		return formatWait(d)
	}
	return ""
}

// parseQuestionWait takes "0" (never) or a duration from 1m to 24h.
func parseQuestionWait(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d < 0 || (d > 0 && d < minQuestionWait) || d > maxQuestionWait {
		return 0, fmt.Errorf("question_wait is 0 (never) or a duration from 1m to 24h, such as 10m")
	}
	return d, nil
}

// formatWait writes a question wait the way it is read back: whole minutes
// as "10m", nothing as "0".
func formatWait(d time.Duration) string {
	switch {
	case d == 0:
		return "0"
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

// policyStatus is the switch as it stands.
func (n *Node) policyStatus() PolicyStatus {
	subagents, fallback := n.subagentsOn(), formatWait(n.originFallback())
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	return PolicyStatus{AutoResume: a.on, QuestionWait: formatWait(a.wait), Recoveries24h: a.recentLocked(n.now(), 24*time.Hour),
		CursorSubagentVariants: subagents, OriginFallback: fallback}
}

func (n *Node) policyGet(context.Context, Caller, json.RawMessage) (any, error) {
	return n.policyStatus(), nil
}

// policySet changes the switch, the question wait and the origin fallback,
// keeps them in policy.json and tells every client. Turning the switch off
// cancels every pending attempt and question skip; turning it on looks at
// what already waits. A new origin fallback applies to the cards that come
// after it. The subagent models switch is not its to change
// (cursor.subagents.set).
func (n *Node) policySet(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		AutoResume     *bool           `json:"auto_resume"`
		QuestionWait   *string         `json:"question_wait"`
		OriginFallback *string         `json:"origin_fallback"`
		Subagents      json.RawMessage `json:"cursor_subagent_variants"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Subagents != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "cursor_subagent_variants is set with cursor.subagents.set")
	}
	if a.AutoResume == nil && a.QuestionWait == nil && a.OriginFallback == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "give auto_resume, question_wait and/or origin_fallback")
	}
	n.policyFileMu.Lock()
	defer n.policyFileMu.Unlock()
	ar := n.ar
	ar.mu.Lock()
	on, wait := ar.on, ar.wait
	ar.mu.Unlock()
	if a.AutoResume != nil {
		on = *a.AutoResume
	}
	if a.QuestionWait != nil {
		d, err := parseQuestionWait(*a.QuestionWait)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
		}
		wait = d
	}
	fallback := n.originFallback()
	if a.OriginFallback != nil {
		d, err := parseOriginFallback(*a.OriginFallback)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
		}
		fallback = d
	}
	f := policyFile{AutoResume: on, QuestionWait: formatWait(wait), CursorSubagentVariants: n.subagentsOn()}
	if fallback != defaultOriginFallback {
		f.OriginFallback = formatWait(fallback)
	}
	if err := n.writePolicyLocked(f); err != nil {
		return nil, err
	}
	n.setOriginFallback(fallback)
	ar.mu.Lock()
	was, waited := ar.on, ar.wait
	ar.on, ar.wait = on, wait
	ar.mu.Unlock()
	by := "local"
	if c.Remote {
		by = c.Device
	}
	n.log.Info("auto-resume switch", "on", on, "question_wait", formatWait(wait), "origin_fallback", formatWait(fallback), "by", by)
	if was && !on {
		n.arCancelAll()
	}
	if on && (!was || wait != waited) {
		n.arRescheduleAsks()
		n.arLookAgain()
	}
	st := n.policyStatus()
	n.EmitData(eventPolicyChanged, "", st)
	return st, nil
}
