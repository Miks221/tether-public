package rpc

import (
	"context"
	"time"
)

// SetTimeouts shortens the call timeouts and the handshake retry delay.
func (c *Client) SetTimeouts(read, write, retry time.Duration) {
	c.readTimeout, c.writeTimeout, c.retryAfter = read, write, retry
}

// Timeouts reports the call timeouts and the handshake retry delay.
func (c *Client) Timeouts() (read, write, retry time.Duration) {
	return c.readTimeout, c.writeTimeout, c.retryAfter
}

// PostPath sends an empty message to path through the client's one way out.
func (c *Client) PostPath(ctx context.Context, path string) error { return c.postPath(ctx, path) }

// ForgeMethod makes a Method from a raw id, as no other package can: a
// fresh copy of one of the ten, or none of them.
func ForgeMethod(id uint8) Method { return Method{id} }

// ReadRecord reads the daemon's records in root as a dial would.
func ReadRecord(root string, p Profile) (pid int, start time.Time, version string, err error) {
	rec, err := readRecord(root, &p)
	return rec.pid, rec.start, rec.version, err
}

// StartTolerance is how far apart the recorded and actual starts may be.
const StartTolerance = startTolerance

// CheckStart is the start-time check of the peer checks.
func CheckStart(actual, recorded time.Time) error { return checkStart(actual, recorded) }
