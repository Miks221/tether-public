package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

// openPath is the folder cursor.open, codex.open and kiro.open work on: the
// caller's, else [workspace] default, cleaned so that the folder checked is
// the one the app gets (.. is not resolved through a symlink later). It is
// not checked here.
func (n *Node) openPath(args json.RawMessage) (string, error) {
	var a struct {
		Path string `json:"path"`
	}
	if len(bytes.TrimSpace(args)) > 0 {
		if err := decodeArgs(args, &a); err != nil {
			return "", err
		}
	}
	if a.Path == "" {
		a.Path = n.cfg.Workspace.Default
	}
	if a.Path == "" {
		return "", protocol.NewError(protocol.CodeBadRequest, "no folder given and [workspace] default is not set in node.toml")
	}
	return filepath.Clean(a.Path), nil
}

// codexOpen shows a new conversation draft working in the folder in the
// Codex desktop app, starting the app when needed; nothing is sent.
func (n *Node) codexOpen(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if n.codex.disabled {
		return nil, protocol.NewError(protocol.CodeUnsupported, "Codex is disabled in node.toml")
	}
	dir, err := n.openPath(args)
	if err != nil {
		return nil, err
	}
	if _, err := n.codexWorkspace(dir); err != nil {
		return nil, err
	}
	// a message being delivered has the app show its conversation: do not pull the window away
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case n.codex.send <- struct{}{}:
		defer func() { <-n.codex.send }()
	case <-ctx.Done():
		return nil, protocol.NewError(protocol.CodeUnavailable, "a Codex message is still being delivered; try again")
	}
	if err := codex.OpenNewThread(dir); err != nil {
		n.log.Warn("codex open failed", "err", logReason(err.Error()))
		return nil, protocol.NewError(protocol.CodeUnavailable, "could not open the Codex app")
	}
	return map[string]any{"done": true, "path": dir}, nil
}

// kiroOpen opens the folder in Kiro with its command line, starting Kiro
// when needed; kiro.conversation.new can then start a conversation there.
func (n *Node) kiroOpen(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	h := n.kiro
	if h.disabled {
		return nil, protocol.NewError(protocol.CodeUnsupported, "Kiro is disabled in node.toml")
	}
	dir, err := n.openPath(args)
	if err != nil {
		return nil, err
	}
	if _, err := n.projectFolder(dir, "Kiro", h.paths.Home); err != nil {
		return nil, err
	}
	if err := h.open(ctx, dir); err != nil {
		switch {
		case errors.Is(err, kiro.ErrNoCLI), errors.Is(err, kiro.ErrBatchCLI):
			return nil, protocol.NewError(protocol.CodeUnavailable, "%v", err)
		}
		n.log.Warn("kiro open failed", "err", logReason(err.Error()))
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro did not open the folder")
	}
	return map[string]any{"done": true, "path": dir}, nil
}
