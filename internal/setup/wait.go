package setup

import (
	"context"
	"fmt"
	"time"
)

// WaitForNode calls ping until it succeeds or limit passes. The first try
// is immediate. every is the gap between tries.
func WaitForNode(ctx context.Context, every, limit time.Duration, ping func() error) error {
	if every <= 0 {
		every = 500 * time.Millisecond
	}
	if limit <= 0 {
		limit = 30 * time.Second
	}
	deadline := time.Now().Add(limit)
	var last error
	for {
		if err := ping(); err == nil {
			return nil
		} else {
			last = err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("local node did not answer within %s: %w", limit, last)
		}
		timer := time.NewTimer(every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// RelayState is the relay field of cursor.status.
type RelayState struct {
	Connected bool
	LastError string
	URL       string
}

// Matches reports whether the node is connected to want. An empty URL
// means this node did not report one.
func (st RelayState) Matches(want string) bool {
	if !st.Connected {
		return false
	}
	if st.URL == "" || want == "" {
		return true
	}
	return st.URL == want
}

// otherRelayGrace is how long a node may stay on another relay (an old
// process still answering during a restart) before RelayWait gives up.
var otherRelayGrace = 15 * time.Second

// RelayWait polls Status until the relay is connected. A line on lines
// (Enter) calls Reconnect and checks again immediately. A nil lines
// channel only polls.
type RelayWait struct {
	Every     time.Duration
	Status    func() (RelayState, error)
	Reconnect func() error
	OnError   func(string)
	WantURL   string
}

// Until returns nil when the relay is connected. It returns ctx.Err when
// ctx ends first, and Status's error when a poll fails.
func (w RelayWait) Until(ctx context.Context, lines <-chan string) error {
	var last string
	seen := false
	var elsewhere time.Time // since when the node has been on another relay
	for {
		st, err := w.Status()
		if err != nil {
			return err
		}
		if st.Matches(w.WantURL) {
			return nil
		}
		if !st.Connected {
			elsewhere = time.Time{}
		} else if elsewhere.IsZero() {
			elsewhere = time.Now()
		} else if time.Since(elsewhere) >= otherRelayGrace {
			// still on another relay: the running node read another node.toml; waiting cannot help
			return fmt.Errorf("the node is connected to %s, not %s; restart tether and run setup again", st.URL, w.WantURL)
		}
		if w.OnError != nil && st.LastError != "" && (!seen || st.LastError != last) {
			last = st.LastError
			seen = true
			w.OnError(last)
		}
		every := w.Every
		if every <= 0 {
			every = 2 * time.Second
		}
		timer := time.NewTimer(every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case _, ok := <-lines:
			timer.Stop()
			if !ok {
				lines = nil
				continue
			}
			if w.Reconnect != nil {
				if err := w.Reconnect(); err != nil && w.OnError != nil {
					w.OnError(err.Error())
				}
			}
		case <-timer.C:
		}
	}
}
