package mail

import "errors"

// Error codes the tools return as "<code>: <explanation>". Explanations
// never repeat what the caller sent.
const (
	CodeNotAllowed    = "not_allowed"
	CodeHopLimit      = "hop_limit"
	CodeQuotaExceeded = "quota_exceeded"
	CodeTooLarge      = "too_large"
	CodeRefusedSecret = "refused_secret"
	CodeBadRequest    = "bad_request"
	CodePaused        = "paused"
	CodeMailboxFull   = "mailbox_full"
	CodeNotFound      = "not_found"
)

// Error is a refusal the caller may see.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

func refuse(code, msg string) error { return &Error{Code: code, Msg: msg} }

// ErrRevoked ends a wait whose key was replaced or whose participant was
// removed; the entry answers it as any unknown key.
var ErrRevoked = errors.New("mail: the key is no longer valid")

// ErrUnknown: no such participant, watch token or machine.
var ErrUnknown = errors.New("mail: unknown")

// codeOf returns err's code, "" for an internal error.
func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
