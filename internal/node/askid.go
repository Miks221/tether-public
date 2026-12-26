package node

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"regexp"
	"strings"
)

// askIDPattern is the card id a page, a push and a command line may carry:
// it needs no quoting in a shell. A host's own id that does not fit gets a
// stand-in; the host still gets its own id back when the card is answered.
var askIDPattern = regexp.MustCompile(`^[0-9A-Za-z_.:\-]{1,128}$`)

var askIDCode = base32.StdEncoding.WithPadding(base32.NoPadding)

// safeAskID is id when it fits askIDPattern, else <host>-ask-<code>. The
// code comes from host, conv and id, so every report of the same card gives
// the same stand-in; an empty id gets a random one.
func safeAskID(host, conv, id string) string {
	if askIDPattern.MatchString(id) {
		return id
	}
	if id == "" {
		return newAskID(host)
	}
	sum := sha256.Sum256([]byte(host + "\x00" + conv + "\x00" + id))
	return host + "-ask-" + strings.ToLower(askIDCode.EncodeToString(sum[:10]))
}

func newAskID(host string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return host + "-ask-" + strings.ToLower(askIDCode.EncodeToString(b[:]))
}
