package node

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/protocol"
)

var executionChoices = map[string][]string{
	hostClaude:      {"manual", "plan", "acceptEdits", "dontAsk"},
	hostCodex:       {"standard", "network", "auto", "full"},
	hostCursor:      {"native", "ask", "sandbox", "full"},
	hostKiro:        {"native", "manual", "files", "auto"},
	hostDSH:         {"native", "workspace", "full"},
	hostAntigravity: {"native", "ask", "sandbox", "auto", "eager"},
}

type executionPolicy struct {
	mu    sync.RWMutex
	modes map[string]string
}

type executionChange struct {
	Host    string `json:"host"`
	Mode    string `json:"mode"`
	Confirm bool   `json:"confirm"`
}

func (change executionChange) valid() bool {
	return slices.Contains(executionChoices[change.Host], change.Mode)
}

func (change executionChange) confirmed() bool {
	return change.Confirm || (change.Mode != "full" && change.Mode != "eager")
}

func (server *Node) executionPath() string {
	return filepath.Join(server.cfg.Paths.Config, "execution.json")
}

func (server *Node) registerExecution() {
	server.HandleLocal("execution.get", func(context.Context, Caller, json.RawMessage) (any, error) {
		return server.executionStatus(), nil
	})
	server.HandleLocal("execution.set", server.setExecution)
	raw, err := readCappedFile(server.executionPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var saved map[string]string
	if err != nil || json.Unmarshal(raw, &saved) != nil {
		server.log.Warn("execution.json unreadable; using defaults")
		return
	}
	for host, mode := range saved {
		if !slices.Contains(executionChoices[host], mode) {
			server.log.Warn("invalid execution mode; using defaults")
			return
		}
	}
	server.execution.modes = saved
}

func (policy *executionPolicy) current(host string) string {
	if mode := policy.modes[host]; mode != "" {
		return mode
	}
	return executionChoices[host][0]
}

func (server *Node) executionMode(host string) string {
	server.execution.mu.RLock()
	defer server.execution.mu.RUnlock()
	return server.execution.current(host)
}

func (server *Node) executionStatus() map[string]string {
	server.execution.mu.RLock()
	defer server.execution.mu.RUnlock()
	out := make(map[string]string, len(executionChoices))
	for host := range executionChoices {
		out[host] = server.execution.current(host)
	}
	return out
}

func (server *Node) setExecution(_ context.Context, caller Caller, args json.RawMessage) (any, error) {
	if caller.Remote || caller.Share != "" {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	var change executionChange
	if json.Unmarshal(args, &change) != nil || !change.valid() {
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown host or unsupported execution mode")
	}
	if !change.confirmed() {
		return nil, protocol.NewError(protocol.CodeBadRequest, "this mode permits unattended commands from authorized senders; use --confirm on the host computer")
	}
	policy := &server.execution
	policy.mu.Lock()
	defer policy.mu.Unlock()
	next := make(map[string]string, len(executionChoices))
	maps.Copy(next, policy.modes)
	next[change.Host] = change.Mode
	raw, err := json.Marshal(next)
	if err != nil || fsutil.WriteFileAtomic(server.executionPath(), raw, 0600) != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "execution mode was not saved; nothing changed")
	}
	policy.modes = next
	server.log.Info("execution mode changed", "host", change.Host, "mode", change.Mode)
	return map[string]string{change.Host: change.Mode}, nil
}
