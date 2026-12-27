package node

import (
	"context"
	"errors"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
	"github.com/Miks221/tether-public/pkg/pluginsdk"
)

type codexRetry struct {
	policy    plugin.CodexPolicy
	turn      string
	at        time.Time
	attempt   int
	due       time.Time
	active    bool
	failures  int
	continued string
}

func (n *Node) cancelCodexRetry(id string) {
	if !codex.ValidID(id) || !n.plugins.CodexRetryPolicy().Covers(n.now()) {
		return
	}
	host := n.codex
	host.mu.Lock()
	defer host.mu.Unlock()
	host.retries[id] = &codexRetry{at: n.now()}
}

func (n *Node) observeCodexFailure(thread codex.Thread, state codex.State) bool {
	failure := state.Failure
	if state.Ended != "error" || state.Generating || failure == nil || state.EndedTurn == "" {
		return false
	}
	policy := n.plugins.CodexRetryPolicy()
	now := n.now()
	if !policy.Covers(failure.At) || failure.At.After(now) {
		return false
	}
	host := n.codex
	host.mu.Lock()
	last := host.retries[thread.ID]
	if last != nil && (last.turn == state.EndedTurn || !failure.At.After(last.at)) {
		host.mu.Unlock()
		return last.turn == state.EndedTurn
	}
	if now.Sub(failure.At) > codexLookback || host.tracked(thread.ID) {
		host.mu.Unlock()
		return false
	}
	job := &codexRetry{policy: policy, turn: state.EndedTurn, at: failure.At, attempt: 1}
	if last != nil && last.policy == policy && last.continued == job.turn {
		job.attempt = last.attempt + 1
	}
	host.retries[thread.ID] = job
	asking := host.askN[thread.ID] > 0
	host.mu.Unlock()
	if failure.Kind == "billing" {
		n.codexBillingStop(thread.ID, state.EndedTurn)
	} else if asking || n.Queue.Len(thread.ID) > 0 {
		return false
	}
	return n.hq.goRun(func() {
		delay := policy.Delay(n.ctx, pluginsdk.CodexFailure{Kind: failure.Kind, Attempt: job.attempt, RetryAfterMS: failure.RetryAfter.Milliseconds()})
		if failure.Kind == "billing" {
			return
		}
		if delay <= 0 {
			n.convPush(webpush.KindError, hostCodex, thread.ID, state.EndedTurn)
			return
		}
		host.mu.Lock()
		defer host.mu.Unlock()
		job.due = now.Add(delay)
		if hinted := failure.At.Add(failure.RetryAfter); hinted.After(job.due) {
			job.due = hinted
		}
	})
}

func (n *Node) codexBillingStop(id, turn string) {
	n.convPushAs(webpush.KindError, hostCodex, id, turn, "billing")
	n.EmitData(protocol.EventConversation, id, map[string]string{"type": "codex", "action": "retry_stopped", "reason": "billing"})
}

func (n *Node) runDueCodexRetries() {
	now := n.now()
	host := n.codex
	policy := n.plugins.CodexRetryPolicy()
	host.mu.Lock()
	defer host.mu.Unlock()
	for id, job := range host.retries {
		if job.active {
			continue
		}
		if job.turn != "" && job.policy != policy {
			delete(host.retries, id)
			continue
		}
		if job.due.IsZero() {
			if now.Sub(job.at) > codexLookback && !host.tracked(id) && !host.gen[id] {
				delete(host.retries, id)
			}
			continue
		}
		if now.Before(job.due) {
			continue
		}
		job.due = time.Time{}
		job.active = true
		n.hq.goRun(func() {
			n.retryCodex(id, job)
			host.mu.Lock()
			job.active = false
			host.mu.Unlock()
		})
	}
}

func (n *Node) retryCodex(id string, job *codexRetry) {
	host := n.codex
	if job.policy != n.plugins.CodexRetryPolicy() {
		return
	}
	if !host.canResume() {
		n.convPush(webpush.KindError, hostCodex, id, job.turn)
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 15*time.Second)
	defer cancel()
	retryLater := func() {
		host.mu.Lock()
		defer host.mu.Unlock()
		job.due = n.now().Add(min(5*time.Minute, 30*time.Second<<min(4, job.failures)))
		job.failures++
	}
	reader, err := n.codexReader()
	if err != nil {
		retryLater()
		return
	}
	thread, err := reader.Thread(ctx, id)
	if err != nil {
		if !errors.Is(err, codex.ErrNotFound) {
			retryLater()
		}
		return
	}
	current := func() bool {
		if job.policy != n.plugins.CodexRetryPolicy() || n.Queue.Len(id) > 0 {
			return false
		}
		if n.hq.awaitingTurn(id, n.now()) || ctx.Err() != nil {
			retryLater()
			return false
		}
		latest, err := reader.Thread(ctx, id)
		if err != nil {
			if !errors.Is(err, codex.ErrNotFound) {
				retryLater()
			}
			return false
		}
		if latest.Rollout != thread.Rollout || latest.Cwd != thread.Cwd {
			return false
		}
		state, err := reader.State(latest)
		if err != nil {
			retryLater()
			return false
		}
		if state.Generating || state.Ended != "error" || state.EndedTurn != job.turn || state.Failure == nil || state.Failure.Kind == "billing" || !state.Failure.At.Equal(job.at) {
			return false
		}
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.retries[id] == job && !host.closed && host.askN[id] == 0 && host.firsts[id] == nil
	}
	done, waited, err := n.lineUp(ctx, id)
	if err != nil {
		return
	}
	defer done()
	if waited || !current() {
		return
	}
	select {
	case host.send <- struct{}{}:
		n.beginBusy()
		defer func() { <-host.send; n.endBusy() }()
	default:
		retryLater()
		return
	}
	host.mu.Lock()
	busy, full := host.tracked(id) || host.gen[id], host.slots >= codexFirstTurns
	host.mu.Unlock()
	if busy {
		return
	}
	if full {
		retryLater()
		return
	}
	state, err := reader.State(thread)
	if err != nil {
		retryLater()
		return
	}
	if !current() {
		return
	}
	options := codex.TurnOptions{RetryTurn: job.turn, FailedAt: job.at, StillCurrent: current, NoQueue: true, Execution: "standard", Model: state.Settings.Model, Effort: state.Settings.Effort}
	if state.ReadOnly {
		options.Execution = "read-only"
	}
	delivery, err := n.codexResume(ctx, thread, "", options)
	if err != nil {
		var deferred *codex.RetryDeferred
		switch {
		case errors.Is(err, codex.ErrRetryChanged):
		case errors.Is(err, codex.ErrRetryBilling):
			n.codexBillingStop(id, job.turn)
		case errors.As(err, &deferred):
			host.mu.Lock()
			job.due = deferred.Until
			host.mu.Unlock()
		case errors.Is(err, codex.ErrUnconfirmed):
			n.convPush(webpush.KindError, hostCodex, id, job.turn)
			n.log.Warn("codex automatic resume not confirmed", "conversation", id)
		default:
			retryLater()
		}
		return
	}
	host.mu.Lock()
	job.continued = delivery.TurnID
	host.mu.Unlock()
	n.log.Info("codex automatic resume", "conversation", id, "attempt", job.attempt)
}
