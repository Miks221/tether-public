package node

import (
	"context"
	"errors"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (h *codexHost) reserve(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.closed:
		return protocol.NewError(protocol.CodeUnavailable, "the node is stopping")
	case h.slots >= codexFirstTurns:
		return protocol.NewError(protocol.CodeUnavailable, "%d Codex turns are already running; try again when one has finished", codexFirstTurns)
	case id != "" && (h.tracked(id) || h.askN[id] > 0):
		return protocol.NewError(protocol.CodeUnavailable, "Codex is still working on this conversation")
	}
	if id != "" {
		h.created[id] = true
	}
	h.slots++
	h.runs.Add(1)
	return nil
}

func (h *codexHost) register(ft firstTurn) {
	id := ft.ThreadID()
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.created, id)
	h.firsts[id] = ft
	h.gen[id] = true
}

func codexModelRefused() error {
	return protocol.NewError(protocol.CodeUnavailable, "Codex did not take the model or effort; nothing was sent")
}

func codexUnconfirmed() error {
	return protocol.NewError(protocol.CodeUnavailable, "Codex did not confirm delivery; the message may have gone out; check the conversation before retrying")
}

func codexNeedsSharedDesktop() error {
	return protocol.NewError(protocol.CodeUnavailable, "Codex live input requires a shared desktop; nothing was sent")
}

var resumeCodexTurn = codex.ResumeTurn

func (server *Node) codexExecution(share string) string {
	if share != "" {
		return "standard"
	}
	return server.executionMode(hostCodex)
}

func (server *Node) codexClientSend(id string) error {
	server.hq.judgeMu.Lock()
	defer server.hq.judgeMu.Unlock()
	if server.hq.handbacks[id] {
		return protocol.NewError(protocol.CodeUnavailable, "Codex is returning to the desktop; nothing was sent")
	}
	server.clientSendLocked(id)
	return nil
}

func (server *Node) codexSteer(ctx context.Context, caller Caller, id, text string, options codex.TurnOptions) (any, bool, error) {
	if _, tracked := server.codexFirst(id); !tracked {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, codexSendBudget)
	defer cancel()
	done, _, err := server.lineUp(ctx, id)
	if err != nil {
		return nil, true, protocol.NewError(protocol.CodeUnavailable, "Codex delivery is busy; nothing was sent")
	}
	defer done()
	return server.codexSteerLocked(ctx, caller, id, text, options)
}

func (server *Node) codexSteerLocked(ctx context.Context, caller Caller, id, text string, options codex.TurnOptions) (any, bool, error) {
	if err := server.codexClientSend(id); err != nil {
		return nil, true, err
	}
	active, _ := server.codexFirst(id)
	steerer, supported := active.(interface {
		Steer(context.Context, string, codex.TurnOptions) (string, error)
	})
	if !supported || server.codex.asking(id) {
		return nil, false, nil
	}
	options.Execution = server.codexExecution(caller.Share)
	turn, err := steerer.Steer(ctx, text, options)
	if errors.Is(err, codex.ErrSteerOptions) {
		return nil, false, nil
	}
	if errors.Is(err, codex.ErrUnconfirmed) {
		return nil, true, codexUnconfirmed()
	}
	if err != nil {
		return nil, true, protocol.NewError(protocol.CodeUnavailable, "Codex refused live input; nothing was sent")
	}
	server.EmitData(protocol.EventConversation, id, map[string]string{"type": "codex", "action": "sent", "turn_id": turn})
	return map[string]any{"sent": true, "how": "steer", "turn_id": turn}, true, nil
}

var steerSharedCodex = codex.SteerShared
var interruptSharedCodex = codex.InterruptShared

func (server *Node) codexSharedSteer(ctx context.Context, caller Caller, thread codex.Thread, turn, text string, options codex.TurnOptions) (any, bool, error) {
	if _, err := server.codexWorkspace(codex.PlainPath(thread.Cwd)); err != nil {
		return nil, true, err
	}
	ctx, cancel := context.WithTimeout(ctx, codexSendBudget)
	defer cancel()
	options.Execution = server.codexExecution(caller.Share)
	confirmed, err := steerSharedCodex(ctx, server.codex.paths, thread, turn, text, options)
	if errors.Is(err, codex.ErrNoShared) || errors.Is(err, codex.ErrActiveWriter) {
		return nil, true, codexNeedsSharedDesktop()
	}
	if errors.Is(err, codex.ErrSteerOptions) {
		return nil, false, nil
	}
	if errors.Is(err, codex.ErrUnconfirmed) {
		return nil, true, codexUnconfirmed()
	}
	if err != nil {
		return nil, true, protocol.NewError(protocol.CodeUnavailable, "Codex refused shared live input; nothing was sent")
	}
	server.EmitData(protocol.EventConversation, thread.ID, map[string]string{"type": "codex", "action": "sent", "turn_id": confirmed})
	return map[string]any{"sent": true, "how": "steer", "turn_id": confirmed}, true, nil
}

func (server *Node) codexHandback(ctx context.Context, id, turn string) (any, error) {
	done, _, err := server.lineUp(ctx, id)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Codex delivery is busy")
	}
	defer done()
	active, _ := server.codexFirst(id)
	if turn == "" || active == nil || active.TurnID() != turn {
		return nil, protocol.NewError(protocol.CodeBadRequest, "managed turn changed")
	}
	server.hq.judgeMu.Lock()
	server.hq.handbacks[id] = true
	server.hq.judgeMu.Unlock()
	defer func() {
		server.hq.judgeMu.Lock()
		delete(server.hq.handbacks, id)
		server.hq.judgeMu.Unlock()
	}()
	server.hostInterrupted(id, true)
	if err := active.Interrupt(ctx); err != nil {
		select {
		case <-active.Done():
		default:
			return nil, protocol.NewError(protocol.CodeUnavailable, "Codex did not confirm interruption; check the conversation")
		}
	}
	select {
	case <-active.Done():
		return map[string]any{"stopped": true, "released": true}, nil
	case <-ctx.Done():
		return nil, protocol.NewError(protocol.CodeUnavailable, "still waiting for Codex to release this conversation")
	}
}

// codexResume runs only when there was no desktop listener. In particular,
// a bad peer or a lost start-turn reply never reaches this path.
func (n *Node) codexResume(ctx context.Context, t codex.Thread, text string, opt codex.TurnOptions) (codex.Delivery, error) {
	ws, err := n.codexWorkspace(codex.PlainPath(t.Cwd))
	if err != nil {
		if opt.RetryTurn != "" {
			return codex.Delivery{}, codex.ErrRetryChanged
		}
		return codex.Delivery{}, err
	}
	h := n.codex
	if err := h.reserve(t.ID); err != nil {
		return codex.Delivery{}, err
	}
	opt.Decide = n.codexDecide
	ft, d, err := resumeCodexTurn(ctx, n.ctx, h.paths, t, ws, text, opt)
	if ft == nil {
		h.endFirst(t.ID)
		h.runs.Done()
		switch {
		case opt.RetryTurn != "" && err != nil:
			return d, err
		case errors.Is(err, codex.ErrActiveWriter):
			return d, codex.ErrActiveWriter
		case errors.Is(err, codex.ErrModelRefused):
			return d, codexModelRefused()
		case errors.Is(err, codex.ErrUnconfirmed):
			return d, codexUnconfirmed()
		case err != nil:
			return d, protocol.NewError(protocol.CodeUnavailable, "Codex could not resume this conversation or start its next turn")
		}
		return d, nil
	}
	h.register(ft)
	n.EmitData(protocol.EventConversation, t.ID, map[string]any{"type": "codex", "generating": true})
	n.hq.turnBegan(t.ID, n.now())
	n.noteHost(hostCodex, t.ID)
	go n.codexHandOff(ft, false)
	return d, nil
}
