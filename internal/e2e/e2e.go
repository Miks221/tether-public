// Package e2e is the end-to-end layer of a client's session with a node
// through the relay (design D3): a handshake on the connection the relay
// spliced, then AES-256-GCM frames both ways. The relay passes messages on
// and learns neither keys nor plaintext; a message it changes, replays,
// reorders or takes to another node ends the session. The browser's client
// side is web/app/e2e.js; both are held to testdata/vectors.json.
//
// The handshake is four binary messages (h1 and h2 are SHA-256):
//
//	C1 client→node  "TE2E" ‖ 0x01 ‖ mode ‖ client ephemeral X25519 key (32) ‖ client random (16)
//	N1 node→client  len(node id) ‖ node id ‖ node Ed25519 key (32) ‖ node ephemeral X25519 key (32) ‖ signature (64)
//	                signature = Ed25519(node key, PrefixE2ENode ‖ h1), h1 = SHA-256(C1 ‖ N1 up to the signature)
//	C2 client→node  frame 0 of its direction: the device and its signature over PrefixE2EClient ‖ h2
//	                (session mode), or a pairing (pairing mode, D6)
//	N2 node→client  frame 0 of its direction: {"ok":true,"node":id,"name":name}, or an error before the node closes
//
// The client checks N1 against the node id and key pinned for the node
// before it sends anything else. ss is X25519 of the two ephemeral keys
// (all zero is refused), h2 = SHA-256(h1 ‖ the signature), and
// HKDF-SHA256(ss, salt h2, info "tether-e2e-v1 keys") gives 64 bytes: the
// client→node key, then the node→client key. A frame is ciphertext ‖ tag;
// its nonce is four zero bytes ‖ BE64(its number in its direction), which
// both ends count and nobody sends; its additional data is "tether-e2e-v1"
// ‖ the direction byte (0x01 client→node, 0x02 node→client).
//
// The package logs nothing, and its errors and close reasons carry no key
// material and no plaintext.
package e2e

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Mode is C1's mode byte: what a session is for.
type Mode byte

const (
	ModeSession Mode = 0x00 // a paired device's session
	ModePairing Mode = 0x01 // a device pairing with a link (D6)
)

const (
	// TagSize is the AES-GCM tag at the end of every frame.
	TagSize = 16
	// MaxClientFrame and MaxNodeFrame bound the plaintext of one frame each
	// way (D1): a client sends up to 1 MiB, a node answers with up to 16
	// MiB (a page of history).
	MaxClientFrame = 1 << 20
	MaxNodeFrame   = 16 << 20
	// MaxClientMessage and MaxNodeMessage are the read limits of the
	// connection each way: D1's 64 bytes over a frame's plaintext limit,
	// which hold its TagSize-byte tag with room to spare. The relay's two
	// legs, the node's call back and a CLI reading through the relay set
	// them with SetReadLimit; a limit below plaintext limit + TagSize closes
	// the connection on frames the sender takes as within bounds.
	MaxClientMessage = MaxClientFrame + 64
	MaxNodeMessage   = MaxNodeFrame + 64
	// HandshakeTimeout bounds a handshake, from its start to N2.
	HandshakeTimeout = 10 * time.Second
)

// Close codes a session ends with. The relay passes a leg's close code and
// reason on to the other leg (D1), so the other end sees them; the reasons
// are fixed texts (closeReason).
const (
	// CloseNormal: the session ended without fault of the other end: a
	// direction used up its 2^32 frame numbers (open another session), the
	// connection failed under it, or this end was not set up for it.
	CloseNormal = 1000
	// CloseProtocol: a message out of the protocol: a text message, a
	// malformed handshake message, a message where none belongs, a frame
	// shorter than its tag or past the last frame number, or one that does
	// not decrypt as the next frame (changed, replayed, reordered, of
	// another session); an ephemeral key of low order.
	CloseProtocol = 4400
	// CloseAuth: authentication failed: N1 is not the pinned node's, C1 is
	// for another mode than the session's, or the node refused C2.
	CloseAuth = 4401
	// CloseTimeout: the handshake took longer than HandshakeTimeout.
	CloseTimeout = 4408
	// CloseVersion: C1 names a handshake version this build does not speak.
	CloseVersion = protocol.CloseVersion
	// CloseTooBig: a frame's plaintext is over its direction's limit.
	CloseTooBig = 4413
)

var (
	// ErrNodeKey: N1 is not the pinned node's: another id or key, or a
	// signature that does not verify. The client sent nothing after C1.
	ErrNodeKey = errors.New("e2e: the node's key is not the one pinned for it")
	// ErrRefused: the node did not accept the client's C2.
	ErrRefused = errors.New("e2e: the node refused the device")
	// ErrMode: C1 is for another mode than the session the relay opened.
	ErrMode      = errors.New("e2e: C1 is not for the session's mode")
	ErrProtocol  = errors.New("e2e: protocol violation")
	ErrTimeout   = errors.New("e2e: the handshake timed out")
	ErrTooBig    = errors.New("e2e: frame over its direction's limit")
	ErrExhausted = errors.New("e2e: the direction used up its frame numbers")
	ErrClosed    = errors.New("e2e: session closed")
)

// Conn carries one session's messages in order, both ways: the WebSocket
// the relay spliced to the other end's, or a pipe in tests.
type Conn interface {
	// Read returns the next message and whether it is binary.
	Read(ctx context.Context) (binary bool, msg []byte, err error)
	// Write sends msg as one binary message.
	Write(ctx context.Context, msg []byte) error
	// Close ends the connection with a close code and a reason the other
	// end sees. It may come while a Read or Write is under way.
	Close(code int, reason string) error
}

const (
	dirClientToNode byte = 0x01
	dirNodeToClient byte = 0x02
	aadPrefix            = "tether-e2e-v1"
	nonceSize            = 12
)

// Tests shorten these.
var (
	handshakeTimeout        = HandshakeTimeout
	maxFrames        uint64 = 1 << 32 // frames per direction
)

// closeReason is the reason a session closed with code gives.
func closeReason(code int) string {
	switch code {
	case CloseProtocol:
		return "e2e: protocol violation"
	case CloseAuth:
		return "e2e: authentication failed"
	case CloseTimeout:
		return "e2e: handshake timed out"
	case CloseVersion:
		return "e2e: handshake version not supported"
	case CloseTooBig:
		return "e2e: frame too big"
	}
	return "e2e: session ended"
}

// guard closes its Conn once, with the first code it is given.
type guard struct {
	Conn
	once sync.Once
	code atomic.Int32 // the code it closed with; 0 while open
}

func (g *guard) close(code int, reason string) {
	g.once.Do(func() {
		g.code.Store(int32(code))
		_ = g.Conn.Close(code, reason)
	})
}

// end closes g with code and its fixed reason.
func (g *guard) end(code int) { g.close(code, closeReason(code)) }

func (g *guard) closedWith() int { return int(g.code.Load()) }

// direction is one way of a session: its AES-GCM key and additional data,
// the number of its next frame, and its plaintext limit.
type direction struct {
	aead cipher.AEAD
	aad  []byte
	max  int
	next uint64
}

func newDirection(key []byte, dir byte, max int) (*direction, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("e2e: session key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("e2e: session key: %w", err)
	}
	return &direction{aead: aead, aad: append([]byte(aadPrefix), dir), max: max}, nil
}

// nonce is four zero bytes and the big-endian number of the next frame.
func (d *direction) nonce() []byte {
	n := make([]byte, nonceSize)
	binary.BigEndian.PutUint64(n[4:], d.next)
	return n
}

// seal makes p the next frame.
func (d *direction) seal(p []byte) ([]byte, error) {
	switch {
	case len(p) > d.max:
		return nil, ErrTooBig
	case d.next >= maxFrames:
		return nil, ErrExhausted
	}
	frame := d.aead.Seal(nil, d.nonce(), p, d.aad)
	d.next++
	return frame, nil
}

// open returns the plaintext of frame as the next frame, or the code to
// close the session with.
func (d *direction) open(frame []byte) ([]byte, int, error) {
	switch {
	case len(frame) < TagSize:
		return nil, CloseProtocol, fmt.Errorf("%w: a frame shorter than its tag", ErrProtocol)
	case len(frame)-TagSize > d.max:
		return nil, CloseTooBig, ErrTooBig
	case d.next >= maxFrames:
		return nil, CloseProtocol, fmt.Errorf("%w: a frame past the last frame number", ErrProtocol)
	}
	p, err := d.aead.Open(nil, d.nonce(), frame, d.aad)
	if err != nil {
		return nil, CloseProtocol, fmt.Errorf("%w: frame %d does not decrypt", ErrProtocol, d.next)
	}
	d.next++
	return p, 0, nil
}

// Session is a session after its handshake: Read and Write carry the
// plaintext of its frames. Read is for one goroutine at a time; Write and
// Close may come from several.
type Session struct {
	conn   *guard
	sendMu sync.Mutex // holds a frame's number from sealing it to its write
	send   *direction
	recvMu sync.Mutex
	recv   *direction
	device string // the node's side: the device C2 authenticated
	node   string // the client's side: the node's name from N2
}

// newSession is a session on c with the two directions' keys, for the
// client's side or the node's.
func newSession(c Conn, c2n, n2c []byte, client bool) (*Session, error) {
	g, ok := c.(*guard)
	if !ok {
		g = &guard{Conn: c}
	}
	up, err := newDirection(c2n, dirClientToNode, MaxClientFrame)
	if err != nil {
		return nil, err
	}
	down, err := newDirection(n2c, dirNodeToClient, MaxNodeFrame)
	if err != nil {
		return nil, err
	}
	if client {
		return &Session{conn: g, send: up, recv: down}, nil
	}
	return &Session{conn: g, send: down, recv: up}, nil
}

// Read returns the plaintext of the next frame. A message that is not that
// frame closes the session (CloseProtocol, or CloseTooBig for one over the
// limit) and is never handed over: a text message, one shorter than a tag
// or past the last frame number, or one that does not decrypt (changed,
// replayed, reordered, of another session).
func (s *Session) Read(ctx context.Context) ([]byte, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	if s.conn.closedWith() != 0 {
		return nil, ErrClosed
	}
	binary, msg, err := s.conn.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("e2e: read: %w", err)
	}
	if !binary {
		s.conn.end(CloseProtocol)
		return nil, fmt.Errorf("%w: a text message", ErrProtocol)
	}
	p, code, err := s.recv.open(msg)
	if err != nil {
		s.conn.end(code)
		return nil, err
	}
	return p, nil
}

// Write sends p as the next frame. A p over the direction's limit is
// refused before anything is sent (ErrTooBig), and the session goes on;
// once the direction has used up its frame numbers the session closes
// instead (ErrExhausted). A failed write closes the session: whether its
// frame went out is not known.
func (s *Session) Write(ctx context.Context, p []byte) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.conn.closedWith() != 0 {
		return ErrClosed
	}
	frame, err := s.send.seal(p)
	if errors.Is(err, ErrExhausted) {
		s.conn.end(CloseNormal)
	}
	if err != nil {
		return err
	}
	if err := s.conn.Write(ctx, frame); err != nil {
		s.conn.end(CloseNormal)
		return fmt.Errorf("e2e: write: %w", err)
	}
	return nil
}

// Close ends the session with a close code and a reason the other end
// sees; only the first close counts.
func (s *Session) Close(code int, reason string) { s.conn.close(code, reason) }

// Device is the device C2 authenticated, on the node's side.
func (s *Session) Device() string { return s.device }

// NodeName is the name the node gave itself in N2, on the client's side.
func (s *Session) NodeName() string { return s.node }
