package codex

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrNoShared = errors.New("codex: shared app-server is not available")

func startShared(life context.Context, paths Paths, limit time.Duration) (*FirstTurn, context.Context, error) {
	run, cancel := context.WithTimeout(life, limit)
	stream, err := dialShared(run, paths)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	wait, cancelWait := context.WithCancel(context.Background())
	turn := &FirstTurn{shared: true, stdin: stream, cancel: cancel, cancelWait: cancelWait, wait: wait, done: make(chan struct{}), pending: map[int]chan rpcReply{}, requests: map[string]context.CancelFunc{}, started: make(chan struct{})}
	context.AfterFunc(run, func() { stream.Close() })
	go turn.serve(stream)
	return turn, run, nil
}

func (turn *FirstTurn) Shared() bool { return turn.shared }

func SteerShared(ctx context.Context, paths Paths, thread Thread, expected, text string, options TurnOptions) (string, error) {
	if !ValidID(thread.ID) || expected == "" {
		return "", ErrBadID
	}
	policy, err := executionFor(options.Execution)
	if err != nil {
		return "", err
	}
	client, _, err := startShared(ctx, paths, time.Minute)
	if err != nil {
		return "", err
	}
	defer func() { client.Kill(); <-client.Done() }()
	if err := client.initialize(ctx, true); err != nil {
		return "", err
	}
	if err := client.checkShared(ctx, thread, options, policy); err != nil {
		return "", err
	}
	return client.sendSteer(ctx, thread.ID, expected, text, options.Images)
}

func (client *FirstTurn) checkShared(ctx context.Context, thread Thread, options TurnOptions, policy executionPolicy) error {
	response, err := client.call(ctx, "thread/resume", map[string]any{"threadId": thread.ID, "excludeTurns": true})
	if err != nil {
		var rpc *serverError
		if errors.As(err, &rpc) && rpc.code == -32600 && rpc.message == "thread "+thread.ID+" already has an active writer" {
			return ErrActiveWriter
		}
		return err
	}
	var resumed threadReply
	if json.Unmarshal(response, &resumed) != nil || resumed.Thread.ID != thread.ID || !sameFile(resumed.Thread.Path, thread.Rollout) || !sameFile(resumed.Cwd, PlainPath(thread.Cwd)) || !policy.matches(resumed) {
		return ErrSteerOptions
	}
	if !policy.full && (len(resumed.Roots) != 1 || !sameFile(resumed.Roots[0], PlainPath(thread.Cwd))) {
		return ErrSteerOptions
	}
	settings := ModelSettings{Model: resumed.Model, Effort: resumed.Effort}
	if !settings.permits(options) || len(resumed.Thread.Status.Flags) != 0 {
		return ErrSteerOptions
	}
	return nil
}

func InterruptShared(ctx context.Context, paths Paths, thread, turn string) error {
	if !ValidID(thread) || turn == "" {
		return ErrBadID
	}
	client, _, err := startShared(ctx, paths, time.Minute)
	if err != nil {
		return err
	}
	defer func() { client.Kill(); <-client.Done() }()
	if err := client.initialize(ctx, true); err != nil {
		return err
	}
	_, err = client.call(ctx, "turn/interrupt", map[string]string{"threadId": thread, "turnId": turn})
	if err == nil {
		return nil
	}
	return dispatchError(err)
}
