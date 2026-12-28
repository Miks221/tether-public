package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

const codexQueuePrefix = "codex_"

func codexSharedTurn(active firstTurn) bool {
	shared, ok := active.(interface{ Shared() bool })
	return ok && shared.Shared()
}

func codexSteerBlocked() error {
	return protocol.NewError(protocol.CodeUnavailable, "Codex cannot steer this turn; nothing was sent")
}

type codexQueueEntry struct {
	ItemID   string `json:"item_id"`
	Preview  string `json:"preview"`
	Text     string `json:"text,omitempty"`
	Editable bool   `json:"editable"`
}

type codexQueueView struct {
	queueView
	CodexItems []codexQueueEntry `json:"codex_items"`
	FollowUp   string            `json:"codex_follow_up"`
	Available  bool              `json:"codex_queue_available"`
}

func queueWantsCodex(args json.RawMessage) bool {
	var request struct {
		WithCodex bool `json:"with_codex"`
	}
	return json.Unmarshal(args, &request) == nil && request.WithCodex
}

func (n *Node) codexQueueThread(ctx context.Context, caller Caller, id string, write bool) (codex.Thread, error) {
	if caller.Share != "" || n.remoteGrant(caller, capability.CodexConversationRead) != nil ||
		(write && (n.remoteGrant(caller, capability.CodexConversationSend) != nil || n.remoteGrant(caller, capability.QueueList) != nil)) {
		return codex.Thread{}, protocol.NewError(protocol.CodeUnauthorized, "unauthorized")
	}
	reader, err := n.codexReader()
	if err != nil {
		return codex.Thread{}, err
	}
	thread, err := reader.Thread(ctx, id)
	if err != nil {
		return codex.Thread{}, n.codexThreadError("codex queue", err)
	}
	return thread, nil
}

func nativeQueueMissing(err error) bool {
	return errors.Is(err, codex.ErrNoShared) || errors.Is(err, codex.ErrQueueUnavailable)
}

func (n *Node) codexQueueList(ctx context.Context, caller Caller, id, full string) (any, error) {
	thread, err := n.codexQueueThread(ctx, caller, id, false)
	if err != nil {
		return nil, err
	}
	done, _, err := n.lineUp(ctx, id)
	if err != nil {
		return nil, codexQueueError(err)
	}
	defer done()
	mode, _ := n.codex.paths.FollowUpMode()
	view := codexQueueView{queueView: n.queueViewOf(id, full), FollowUp: mode, CodexItems: []codexQueueEntry{}}
	result, err := n.codex.nativeQueue(ctx, n.codex.paths, thread, codex.QueueRequest{})
	if nativeQueueMissing(err) {
		if n.codex.hasNativePending(id) {
			return nil, codexQueueError(err)
		}
		return view, nil
	}
	if err != nil {
		return nil, codexQueueError(err)
	}
	view.Available = true
	n.codex.markNativePending(id, len(result.Rows) > 0)
	for _, row := range result.Rows {
		entry := codexQueueEntry{ItemID: codexQueuePrefix + row.ID, Preview: (queue.Item{Text: row.Text}).Preview(), Editable: row.Editable && promptText(row.Text)}
		if entry.Editable && full == entry.ItemID {
			entry.Text = row.Text
		}
		view.CodexItems = append(view.CodexItems, entry)
	}
	return view, nil
}

func codexQueueError(err error) error {
	switch {
	case errors.Is(err, codex.ErrUnconfirmed):
		return protocol.NewError(protocol.CodeUnavailable, "Codex queue change unconfirmed; check the queue before retrying")
	case errors.Is(err, codex.ErrQueueChanged):
		return protocol.NewError(protocol.CodeBadRequest, "queue message changed during edit")
	default:
		return protocol.NewError(protocol.CodeUnavailable, "Codex queue unavailable")
	}
}

func (n *Node) codexQueueChange(ctx context.Context, caller Caller, id string, request codex.QueueRequest) (any, error) {
	request.ID = strings.TrimPrefix(request.ID, codexQueuePrefix)
	if !codex.ValidID(request.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	thread, err := n.codexQueueThread(ctx, caller, id, true)
	if err != nil {
		return nil, err
	}
	if _, err := n.codexWorkspace(codex.PlainPath(thread.Cwd)); err != nil {
		return nil, err
	}
	done, _, err := n.lineUp(ctx, id)
	if err != nil {
		return nil, codexQueueError(err)
	}
	defer done()
	request.Options.Execution = n.codexExecution(caller.Share)
	if _, err := n.codex.nativeQueue(ctx, n.codex.paths, thread, request); err != nil {
		return nil, codexQueueError(err)
	}
	return map[string]bool{"codex_changed": true}, nil
}

func (host *codexHost) markNativePending(id string, pending bool) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if pending {
		host.nativePending[id] = true
	} else {
		delete(host.nativePending, id)
	}
}

func (host *codexHost) hasNativePending(id string) bool {
	host.mu.Lock()
	defer host.mu.Unlock()
	return host.nativePending[id]
}

func (n *Node) codexQueued(ctx context.Context, thread codex.Thread) (bool, error) {
	result, err := n.codex.nativeQueue(ctx, n.codex.paths, thread, codex.QueueRequest{})
	if nativeQueueMissing(err) {
		return n.codex.hasNativePending(thread.ID), nil
	}
	if err != nil {
		return false, codexQueueError(err)
	}
	n.codex.markNativePending(thread.ID, len(result.Rows) > 0)
	return len(result.Rows) > 0, nil
}

func (n *Node) codexEnqueueShared(ctx context.Context, caller Caller, thread codex.Thread, text string, options codex.TurnOptions) (any, error) {
	if caller.Share != "" || n.remoteGrant(caller, capability.CodexConversationRead) != nil || n.remoteGrant(caller, capability.QueueList) != nil {
		return nil, nil
	}
	if _, err := n.codexWorkspace(codex.PlainPath(thread.Cwd)); err != nil {
		return nil, err
	}
	options.Execution = n.codexExecution(caller.Share)
	result, err := n.codex.nativeQueue(ctx, n.codex.paths, thread, codex.QueueRequest{Action: "add", Text: text, Options: options})
	switch {
	case nativeQueueMissing(err), errors.Is(err, codex.ErrSteerOptions), errors.Is(err, codex.ErrActiveWriter):
		return nil, nil
	case errors.Is(err, codex.ErrUnconfirmed):
		return nil, codexUnconfirmed()
	case err != nil:
		return nil, codexQueueError(err)
	case !codex.ValidID(result.SubmissionID):
		return nil, codexUnconfirmed()
	}
	n.codex.markNativePending(thread.ID, true)
	n.cp.invalidate(hostCodex, thread.ID)
	n.EmitData(protocol.EventConversation, thread.ID, map[string]string{"type": "codex", "action": "queued", "item_id": result.SubmissionID})
	return map[string]any{"queued": true, "codex_queue": true, "item_id": result.SubmissionID}, nil
}
