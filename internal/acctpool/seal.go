package acctpool

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// The pool key is 32 random bytes, AES-256-GCM, kept in the tether config
// dir (0600) of every computer in the pool and nowhere else. A computer
// joins with the key's code, which a computer already in the pool prints.

const (
	keyCodePrefix = "tpk1."
	sealAAD       = "tether-account-pool-v1"
	maxPlain      = 32 << 20
)

// ErrNoKey: this computer is not in a pool yet.
var ErrNoKey = errors.New("acctpool: this computer has no pool key (tether account init, or tether account join)")

// ErrBadKeyCode: the text is not a pool key code.
var ErrBadKeyCode = errors.New("acctpool: not a pool key code (it starts with " + keyCodePrefix + ")")

// ErrWrongKey: the pool was sealed with another key.
var ErrWrongKey = errors.New("acctpool: the pool is sealed with another key (join with the code from a computer already in the pool)")

// Key is a pool key.
type Key [32]byte

// NewKey draws a fresh key.
func NewKey() (Key, error) {
	var k Key
	_, err := rand.Read(k[:])
	return k, err
}

// Code is the text another computer joins with.
func (k Key) Code() string { return keyCodePrefix + base64.RawURLEncoding.EncodeToString(k[:]) }

// ParseKeyCode reads a code, tpk1 or tpk2 (surrounding text and whitespace
// allowed).
func ParseKeyCode(text string) (Key, error) {
	var k Key
	if _, ok := codeBody(text, joinCodePrefix); ok {
		k, _, err := ParseJoinCode(text)
		return k, err
	}
	rest, ok := codeBody(text, keyCodePrefix)
	if !ok {
		return k, ErrBadKeyCode
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(b) != len(k) {
		return k, ErrBadKeyCode
	}
	copy(k[:], b)
	return k, nil
}

// codeBody is the base64url text after prefix in text.
func codeBody(text, prefix string) (string, bool) {
	i := strings.Index(text, prefix)
	if i < 0 {
		return "", false
	}
	rest := text[i+len(prefix):]
	end := strings.IndexFunc(rest, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	})
	if end >= 0 {
		rest = rest[:end]
	}
	return rest, true
}

// LoadKey reads the key file; ErrNoKey when it does not exist.
func LoadKey(path string) (Key, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Key{}, ErrNoKey
	}
	if err != nil {
		return Key{}, err
	}
	k, err := ParseKeyCode(string(b))
	if err != nil {
		return Key{}, fmt.Errorf("acctpool: %s does not hold a pool key", filepath.Base(path))
	}
	return k, nil
}

// SaveKey writes the key file (0600), refusing to replace a different key.
func SaveKey(path string, k Key) error {
	if old, err := LoadKey(path); err == nil {
		if old == k {
			return nil
		}
		return errors.New("acctpool: this computer already holds another pool key; remove " + filepath.Base(path) + " first to switch pools")
	} else if !errors.Is(err, ErrNoKey) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, []byte(k.Code()+"\n"), 0o600)
}

// Seal compresses and encrypts doc; the result is standard base64.
func Seal(k Key, doc Doc) (string, error) {
	doc.Format = sealFormat(doc)
	plain, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	zw.Write(plain)
	if err := zw.Close(); err != nil {
		return "", err
	}
	aead, err := newAEAD(k)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, z.Bytes(), []byte(sealAAD))
	return base64.StdEncoding.EncodeToString(out), nil
}

// Open reverses Seal; ErrWrongKey when the key does not fit.
func Open(k Key, sealed string) (Doc, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return Doc{}, errors.New("acctpool: the sealed pool is not base64")
	}
	aead, err := newAEAD(k)
	if err != nil {
		return Doc{}, err
	}
	if len(raw) < aead.NonceSize()+aead.Overhead() {
		return Doc{}, ErrWrongKey
	}
	z, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(sealAAD))
	if err != nil {
		return Doc{}, ErrWrongKey
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return Doc{}, errors.New("acctpool: the pool is damaged")
	}
	plain, err := io.ReadAll(io.LimitReader(zr, maxPlain))
	if err != nil {
		return Doc{}, errors.New("acctpool: the pool is damaged")
	}
	var d Doc
	if err := json.Unmarshal(plain, &d); err != nil {
		return Doc{}, errors.New("acctpool: the pool is damaged")
	}
	if d.Format > docFormat {
		return Doc{}, fmt.Errorf("acctpool: the pool is of a newer format (%d) than this tether (%d)", d.Format, docFormat)
	}
	return d, nil
}

func newAEAD(k Key) (cipher.AEAD, error) {
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
