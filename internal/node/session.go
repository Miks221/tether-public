package node

// A session is one client's exchange with the node once a transport carries
// it: hellos (version negotiation, the node's id), then signed requests
// answered by responses, and the events of what it subscribed to. The
// tailnet entry's /ws WebSocket is the first transport (remote.go); every
// transport runs this same code, so every request goes through the same
// capability.Verifier, device binding, refusal count, idle close,
// revocation check and connection limits.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/protocol"
)

// transport carries one session's frames, one protocol JSON object each.
// The session reads from one goroutine and writes from several; the
// transport keeps writes apart. When the context of a Read or Write ends,
// the transport closes.
type transport interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, frame []byte) error
	// Ping checks that the client is still there.
	Ping(ctx context.Context) error
	// Close ends the session with a close code and a reason the client
	// sees.
	Close(code websocket.StatusCode, reason string)
	// CloseNow ends it at once, without a reason.
	CloseNow()
}

// sessionSpec is what the entry knows of a session before it starts.
type sessionSpec struct {
	entry    string    // the entry it came in through (entryTailnet)
	source   string    // the client's address on that entry
	device   string    // the device the transport authenticated; "" binds the first verified request's
	idleFrom time.Time // start of the wait for a verified request, on the node's clock; zero: the end of the hellos
}

// session is one client session.
type session struct {
	r       *remote
	t       transport
	spec    sessionSpec
	key     string // peerKey of its entry and source: what its slot counts under
	ctx     context.Context
	cancel  context.CancelFunc
	refused atomic.Int32 // requests answered unauthorized

	mu       sync.Mutex
	device   string // spec.device, or the device of the first verified request; later ones must match
	verified bool   // a request verified on the session
	share    string // the share a guest verified as; empty for a paired device
	slot     int    // slotUnverified, slotVerified, or slotReleased
	sub      *Sub
}

const (
	slotUnverified = iota
	slotVerified
	slotReleased
)

// serveSession runs a session on t until it ends. The entry admitted it
// into r.limits under peerKey(spec.entry, spec.source); the session gives
// the slot back when it ends. A device the transport authenticated takes
// the session out of the unverified counts at once.
func (r *remote) serveSession(t transport, spec sessionSpec) {
	ctx, cancel := context.WithCancel(r.n.ctx)
	s := &session{r: r, t: t, spec: spec, key: peerKey(spec.entry, spec.source), ctx: ctx, cancel: cancel, device: spec.device}
	if spec.device != "" {
		s.slot = slotVerified
		r.limits.verified(s.key)
	}
	defer s.releaseSlot()
	defer s.close()
	if !s.hello() {
		t.Close(websocket.StatusPolicyViolation, "hello required")
		return
	}
	idle := time.AfterFunc(s.idleWait(), s.closeUnverified)
	defer idle.Stop()
	go s.keepAlive()
	sem := make(chan struct{}, remoteInFlight)
	for {
		var req protocol.Request
		if err := s.read(ctx, &req); err != nil {
			return
		}
		if protocol.Retired(req.V) {
			s.refuseVersion()
			return
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func() {
			defer func() { <-sem }()
			s.handle(req)
		}()
	}
}

// releaseSlot gives the session's slot back (once).
func (s *session) releaseSlot() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.slot != slotReleased {
		s.r.limits.release(s.key, s.slot == slotVerified)
		s.slot = slotReleased
	}
}

// idleWait is how long the session may still go without a verified
// request: remoteIdle, counted from spec.idleFrom when the transport set it.
func (s *session) idleWait() time.Duration {
	if s.spec.idleFrom.IsZero() {
		return s.r.n.remoteIdle
	}
	return s.r.n.remoteIdle - s.r.n.now().Sub(s.spec.idleFrom)
}

// closeUnverified ends a session that has had no verified request within
// its wait.
func (s *session) closeUnverified() {
	s.mu.Lock()
	verified := s.verified
	s.mu.Unlock()
	if verified {
		return
	}
	s.r.n.log.Info("remote connection closed", "reason", "no-verified-request")
	s.shut("no verified request")
}

// shut ends the session with a policy-violation status.
func (s *session) shut(why string) {
	s.t.Close(websocket.StatusPolicyViolation, why)
	s.cancel()
}

// boundDevice is the session's device, "" before one is bound.
func (s *session) boundDevice() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.device
}

// revoked reports whether the session's device has left the roster
// (revoked, deleted by hand, or the roster cannot be read).
func (s *session) revoked() bool {
	d := s.boundDevice()
	if d == "" {
		return false
	}
	if s.r.roster.Get(d) != nil {
		return false
	}
	return !s.r.n.hasGuest(d)
}

// hello exchanges hello frames and negotiates the protocol version. A
// client that only speaks retired versions gets no hello: the reason comes
// first, and an old page or CLI shows it.
func (s *session) hello() bool {
	ctx, cancel := context.WithTimeout(s.ctx, remoteHelloTimeout)
	defer cancel()
	var h protocol.Hello
	if err := s.read(ctx, &h); err != nil || h.Kind != protocol.KindHello {
		return false
	}
	if onlyRetired(h.Versions) {
		s.refuseVersion()
		return false
	}
	ours := protocol.NewNodeHello(s.r.self, "tether/"+s.r.n.version)
	if err := s.write(ctx, ours); err != nil {
		return false
	}
	if _, err := protocol.Negotiate(ours.Versions, h.Versions); err != nil {
		s.t.Close(websocket.StatusPolicyViolation, "no common protocol version")
		return false
	}
	return true
}

// onlyRetired reports whether a hello lists retired protocol versions only.
func onlyRetired(versions []int) bool {
	for _, v := range versions {
		if !protocol.Retired(v) {
			return false
		}
	}
	return len(versions) > 0
}

// refuseVersion ends the session of a client that speaks a retired
// protocol version, with the code and the reason it shows. It is logged
// once per source and minute (a page that is not reloaded reconnects every
// few seconds), with nothing the client sent.
func (s *session) refuseVersion() {
	if s.r.retiredLog.allow(s.key, s.r.n.now()) {
		s.r.n.log.Info("remote connection closed", "reason", "retired-protocol", "source", s.spec.source)
	}
	s.t.Close(websocket.StatusCode(protocol.CloseVersion), protocol.RetiredReason)
	s.cancel()
}

// keepAlive pings the client every remotePing and ends the session once
// its device has left the roster.
func (s *session) keepAlive() {
	t := time.NewTicker(s.r.n.remotePing)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			if s.revoked() {
				s.r.n.log.Info("remote connection closed", "reason", "device-revoked", "device", s.boundDevice())
				s.shut("device revoked")
				return
			}
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			err := s.t.Ping(ctx)
			cancel()
			if err != nil {
				s.cancel()
				return
			}
		}
	}
}

// handle verifies and runs one request and writes its response.
func (s *session) handle(req protocol.Request) {
	n := s.r.n
	share, reason, err := s.r.verify.Check(req)
	if err != nil {
		s.refuse(req, reason)
		return
	}
	s.mu.Lock()
	if s.device == "" {
		s.device = req.Device
	}
	if share != "" {
		s.share = share
	}
	same := s.device == req.Device
	if same && !s.verified {
		s.verified = true
		if s.slot == slotUnverified {
			// a paired device: its session no longer counts against the
			// limits for peers that cannot sign
			s.slot = slotVerified
			s.r.limits.verified(s.key)
		}
	}
	s.mu.Unlock()
	if !same {
		s.refuseMismatch(req)
		return
	}
	n.noteSeen(req.Device)
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	res, err := n.Do(ctx, Caller{Remote: true, Device: req.Device, Entry: s.spec.entry, Sub: s.subscription, Share: share}, req.Action, req.Args)
	if err != nil {
		var pe *protocol.Error
		if !errors.As(err, &pe) {
			n.log.Error("remote action failed", "action", req.Action, "err", err.Error())
			pe = &protocol.Error{Code: protocol.CodeInternal}
		}
		s.reply(protocol.Response{Kind: protocol.KindRes, ID: req.ID, Error: pe})
		return
	}
	out, err := protocol.OKResponse(req.ID, res)
	if err != nil {
		out = protocol.ErrResponse(req.ID, protocol.CodeInternal, "")
	}
	s.reply(out)
	// unpair revokes this device as its answer is written; the session
	// ends after that answer, not before the client can read it
	if s.revoked() {
		n.log.Info("remote connection closed", "reason", "device-revoked", "device", req.Device)
		s.shut("device revoked")
	}
}

// refuseMismatch refuses a request that verified for another device than
// the session's. A session its first verified request bound counts it as a
// refusal; one whose transport authenticated its device ends.
func (s *session) refuseMismatch(req protocol.Request) {
	if s.spec.device == "" {
		s.refuse(req, "device-mismatch")
		return
	}
	s.unauthorized(req, "device-mismatch")
	s.r.n.log.Warn("remote connection closed", "reason", "device-mismatch")
	s.shut("device mismatch")
}

// refuse answers a bare unauthorized; the remoteMaxRefused-th refusal on a
// session also ends it.
func (s *session) refuse(req protocol.Request, reason string) {
	s.unauthorized(req, reason)
	if s.refused.Add(1) == remoteMaxRefused {
		s.r.n.log.Warn("remote connection closed", "reason", "refused-requests", "count", remoteMaxRefused)
		s.shut("too many refused requests")
	}
}

// unauthorized logs why req is refused and answers it with a bare
// unauthorized.
func (s *session) unauthorized(req protocol.Request, reason string) {
	s.r.n.log.Warn("remote request refused", "reason", reason, "device", logDevice(req.Device))
	s.reply(protocol.ErrResponse(req.ID, protocol.CodeUnauthorized, ""))
}

func (s *session) reply(res protocol.Response) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.write(ctx, res); err != nil {
		s.cancel()
	}
}

// subscription returns the session's hub subscription, creating it and its
// event pump on first use.
func (s *session) subscription() *Sub {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	if s.sub == nil {
		if s.share != "" {
			s.sub = s.r.n.Hub.SubscribeGuest(remoteSubBuffer, s.share)
		} else {
			s.sub = s.r.n.Hub.Subscribe(remoteSubBuffer)
		}
		go s.pump(s.sub)
	}
	return s.sub
}

// pump writes the subscription's events to the client. A subscription the
// hub dropped (the client could not keep up) ends the session; the client
// reconnects and subscribes again.
func (s *session) pump(sub *Sub) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev, ok := <-sub.Events():
			if !ok {
				s.t.Close(websocket.StatusTryAgainLater, "too slow; reconnect")
				s.cancel()
				return
			}
			if s.revoked() {
				s.r.n.log.Info("remote connection closed", "reason", "device-revoked", "device", s.boundDevice())
				s.shut("device revoked")
				return
			}
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			err := s.write(ctx, ev)
			cancel()
			if err != nil {
				s.cancel()
				return
			}
		}
	}
}

func (s *session) close() {
	s.cancel()
	s.mu.Lock()
	if s.sub != nil {
		s.sub.Close()
	}
	s.mu.Unlock()
	s.t.CloseNow()
}

// read reads one frame into v. A frame that does not decode into v ends the
// session with StatusInvalidFramePayloadData, as wsjson.Read does.
func (s *session) read(ctx context.Context, v any) error {
	frame, err := s.t.Read(ctx)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(frame, v); err != nil {
		s.t.Close(websocket.StatusInvalidFramePayloadData, "failed to unmarshal JSON")
		return err
	}
	return nil
}

// write sends v as one frame: a line of JSON, as wsjson.Write does.
func (s *session) write(ctx context.Context, v any) error {
	frame, err := protocol.Encode(v)
	if err != nil {
		return err
	}
	return s.t.Write(ctx, frame)
}
