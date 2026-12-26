package rpc

import (
	"errors"
	"fmt"
	"regexp"
)

var (
	// ErrUnavailable: the daemon is not running (no record, no socket, or
	// nothing listening).
	ErrUnavailable = errors.New("molten rpc: the daemon is not running")
	// ErrPeer: the socket, the daemon's records or the process at the other
	// end failed the checks; nothing was sent.
	ErrPeer = errors.New("molten rpc: the daemon endpoint failed its checks")
	// ErrHandshake: the daemon answered the handshake with another schema
	// revision, process id or local loop setting.
	ErrHandshake = errors.New("molten rpc: the daemon handshake did not match")
	// ErrVersion: the daemon was started by another Cursor version.
	ErrVersion = errors.New("molten rpc: the daemon belongs to another Cursor version")
	// ErrNotAllowed: the request is outside what the client may send.
	ErrNotAllowed = errors.New("molten rpc: request not allowed")
	// ErrTooLarge: the request is over its limit. Nothing was written.
	ErrTooLarge = errors.New("molten rpc: too large")
	// ErrAnswerTooLarge: the answer is over its limit after the request was
	// written. It wraps ErrTooLarge so a size check still matches, and a
	// write uses it to tell a sent request from one that never left.
	ErrAnswerTooLarge = fmt.Errorf("%w: answer", ErrTooLarge)
	// ErrSnapshotTooLarge: the first frame of an interaction stream is over
	// its limit; the session has interactions too large to show.
	ErrSnapshotTooLarge = errors.New("molten rpc: interaction snapshot too large")
	// ErrTransport: the connection failed after the request may have
	// reached the daemon. Callers must not resend a write.
	ErrTransport = errors.New("molten rpc: transport failed")
	// ErrDecode: the answer is not what the method returns.
	ErrDecode = errors.New("molten rpc: bad answer")
)

// Error is a failure the daemon reported: the HTTP status and the Connect
// error code, never its message.
type Error struct {
	Method string
	Status int
	Code   string
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("molten rpc: %s: %d", e.Method, e.Status)
	}
	return fmt.Sprintf("molten rpc: %s: %d %s", e.Method, e.Status, e.Code)
}

var reCode = regexp.MustCompile(`^[a-z_]{1,32}$`)

// cleanCode keeps a Connect code only if it looks like one.
func cleanCode(s string) string {
	if reCode.MatchString(s) {
		return s
	}
	return "unknown"
}

// Reason names why the control plane is unavailable, in the words of the
// node's write admission; "" for errors that are not about the connection.
func Reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrUnavailable):
		return "daemon-missing"
	case errors.Is(err, ErrPeer):
		return "peer"
	case errors.Is(err, ErrHandshake):
		return "handshake"
	case errors.Is(err, ErrVersion):
		return "version"
	}
	return ""
}

// class is the one word a log line gets for err.
func class(err error) string {
	var de *Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &de):
		return "code"
	case errors.Is(err, ErrSnapshotTooLarge):
		return "snapshot-too-large"
	case errors.Is(err, ErrTooLarge):
		return "too-large"
	case errors.Is(err, ErrNotAllowed):
		return "not-allowed"
	case errors.Is(err, ErrTransport):
		return "transport"
	case errors.Is(err, ErrDecode):
		return "decode"
	case errors.Is(err, ErrBadProfile):
		return "profile"
	}
	if r := Reason(err); r != "" {
		return r
	}
	return "other"
}
