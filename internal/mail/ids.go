package mail

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"
)

// Key prefixes: a participant's key, and a machine's watch token (node).
const (
	KeyPrefix   = "tmb_"
	WatchPrefix = "tmw_"
)

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var (
	messageIDPattern = regexp.MustCompile(`^m_[0-9A-HJKMNP-TV-Z]{26}$`)
	namePattern      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	hashPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reqPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)
)

// newMessageID is "m_" and 26 Crockford base32 characters of a 48-bit
// millisecond time and 80 random bits, so ids sort by when they were made.
func newMessageID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	b[0], b[1], b[2], b[3], b[4], b[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	_, _ = rand.Read(b[6:]) // never fails (crypto/rand)
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return "m_" + string(out)
}

// ValidMessageID reports whether id has a message id's form.
func ValidMessageID(id string) bool { return messageIDPattern.MatchString(id) }

// ValidName: a participant's name, 2-32 characters of lower-case letters,
// digits and hyphens starting with a letter.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// ValidHash: a SHA-256 in lower-case hex.
func ValidHash(h string) bool { return hashPattern.MatchString(h) }

// ValidReq: a confirmation request id as the node makes them.
func ValidReq(r string) bool { return reqPattern.MatchString(r) }

// NewKey makes a key with prefix (KeyPrefix or WatchPrefix): 32 random
// bytes in hex.
func NewKey(prefix string) (string, error) {
	if prefix != KeyPrefix && prefix != WatchPrefix {
		return "", fmt.Errorf("mail: unknown key prefix %q", prefix)
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("mail: random key: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

// KeyHash is the SHA-256 of a whole key, in hex: all the mailbox keeps.
func KeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ValidKey reports whether key has the form of a key with prefix.
func ValidKey(prefix, key string) bool {
	if len(key) != len(prefix)+64 || key[:len(prefix)] != prefix {
		return false
	}
	return hashPattern.MatchString(key[len(prefix):])
}
