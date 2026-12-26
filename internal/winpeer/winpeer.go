// Package winpeer checks who serves a named pipe before a client trusts it:
// the server must run as this user, at medium integrity or above, with an
// unrestricted token outside any app container. Codex's desktop router and
// Cursor's agent-host daemon both listen on such pipes without a token of
// their own, so this check is the only thing between them and a sandboxed
// process of the same user squatting the name.
package winpeer

import "errors"

// ErrOtherUser: the pipe is served by a process running as another user.
var ErrOtherUser = errors.New("winpeer: the pipe server runs as another user")
