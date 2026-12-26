package loginsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

// StoreStatus is a redacted view of one credential store.
type StoreStatus struct {
	Present   bool       `json:"present"`
	Valid     bool       `json:"valid"`
	ExpiresAt *time.Time `json:"expires_at"`
	Identity  string     `json:"identity"`
	Store     string     `json:"store,omitempty"`
	StoreKind string     `json:"store_kind,omitempty"`
	Reason    string     `json:"reason,omitempty"`
}

// Status describes both stores and the next synchronization decision.
type Status struct {
	App     string      `json:"app"`
	Enabled bool        `json:"enabled"`
	Desktop StoreStatus `json:"desktop"`
	CLI     StoreStatus `json:"cli"`
	InSync  bool        `json:"in_sync"`
	Next    string      `json:"next"`
	Hint    string      `json:"hint,omitempty"`
	Warning string      `json:"warning,omitempty"`
}

func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func prefix(s string, n int) string {
	r := []rune(visible(s))
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

func maskEmail(s string) string {
	p := strings.LastIndex(s, "@")
	if p < 1 {
		return ""
	}
	return prefix(s[:p], 2) + "***@" + visible(s[p+1:])
}

func identityHash(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:4])
}

func masked(c credentials) string {
	if c.kind == "idc" {
		return identityHash(c.clientID)
	}
	if c.kind == "social" {
		return identityHash(c.profile)
	}
	id := identityHash(c.identity)
	if email := maskEmail(c.email); email != "" {
		if id != "" {
			return email + " (" + id + ")"
		}
		return email
	}
	return id
}

func summarize(c credentials, now time.Time) StoreStatus {
	return StoreStatus{Present: c.present, Valid: c.valid(now), ExpiresAt: timePtr(c.expires), Identity: masked(c)}
}

// Status reads both stores without modifying credentials or the journal.
func (m *Manager) Status(ctx context.Context) []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, jerr := loadJournal(m.statePath())
	var out []Status
	for _, a := range m.apps {
		opctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		source, serr := a.store.ReadDesktop(opctx)
		var target credentials
		var terr error
		if !a.unsupported {
			target, terr = a.store.ReadCLI(opctx)
		}
		now := m.now()
		mixed := len(target.alternatives) > 0
		target = targetFor(source, target, now)
		s := Status{App: a.name, Enabled: a.enabled, Desktop: summarize(source, now), CLI: summarize(target, now), Hint: a.hint, Warning: source.warning}
		s.CLI.Store = a.target
		s.CLI.StoreKind = a.storeKind
		if serr != nil {
			s.Desktop.Reason = StoreReadFailed
		} else {
			s.Desktop.Reason = source.sourceReason(now)
		}
		if a.unsupported {
			s.CLI.Reason = UnsupportedStore
		} else if terr != nil {
			s.CLI.Reason = StoreReadFailed
			if errors.Is(terr, errUninitialized) {
				s.CLI.Reason = CLIStoreUninitialized
				s.Hint = "run kiro-cli once to initialize its database"
			}
		}
		s.InSync = !mixed && serr == nil && terr == nil && source.valid(now) && target.valid(now) && source.identity == target.identity && source.access == target.access && source.refresh == target.refresh
		r := decide(a, source, target, j, Options{}, now)
		if a.enabled {
			switch {
			case serr != nil:
				r = errorResult(a, Options{}, source, target, StoreReadFailed)
			case source.sourceReason(now) != "":
			case a.unsupported:
			case m.conflict(a, source):
				r = errorResult(a, Options{}, source, target, StoreConflict)
			case terr != nil:
				r = errorResult(a, Options{}, source, target, s.CLI.Reason)
			case jerr != nil:
				r = errorResult(a, Options{}, source, target, StateReadFailed)
			}
		}
		if target.problem == TargetUnrecognized {
			s.CLI.Reason = TargetUnrecognized
		}
		if r.Reason == AlreadyWritten && (!target.present || sourceHash(target) != sourceHash(source)) {
			s.Hint = "CLI is logged out or the previous write did not finish; synchronization will resume after the desktop token refreshes"
		}
		s.Next = r.Action
		if r.Reason != "" {
			s.Next += ":" + r.Reason
		}
		out = append(out, s)
		cancel()
	}
	return out
}

// PrintStatus writes redacted status in a human-readable format.
func PrintStatus(w io.Writer, states []Status) {
	for _, s := range states {
		fmt.Fprintf(w, "%s enabled=%t in_sync=%t next=%s\n", s.App, s.Enabled, s.InSync, s.Next)
		for _, x := range []struct {
			name string
			v    StoreStatus
		}{{"desktop", s.Desktop}, {"cli", s.CLI}} {
			exp := "-"
			if x.v.ExpiresAt != nil {
				exp = x.v.ExpiresAt.Format(time.RFC3339)
			}
			fmt.Fprintf(w, "  %s present=%t valid=%t expires_at=%s identity=%s", x.name, x.v.Present, x.v.Valid, exp, visible(x.v.Identity))
			if x.v.StoreKind != "" {
				fmt.Fprintf(w, " store_kind=%s store=%s", x.v.StoreKind, visible(x.v.Store))
			}
			if x.v.Reason != "" {
				fmt.Fprintf(w, " reason=%s", x.v.Reason)
			}
			fmt.Fprintln(w)
		}
		if s.Hint != "" {
			fmt.Fprintf(w, "  %s\n", s.Hint)
		}
		if s.Warning != "" {
			fmt.Fprintf(w, "  %s\n", s.Warning)
		}
	}
}
