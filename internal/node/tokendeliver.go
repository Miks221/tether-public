package node

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/protocol"
)

const hotPollEvery = 150 * time.Millisecond

const (
	hotRowAccess  = "cursorAuth/accessToken"
	hotRowRefresh = "cursorAuth/refreshToken"
	hotRowSignUp  = "cursorAuth/cachedSignUpType"
)

// remoteGrant lets the owner through. A remote caller needs the named
// grant. account.login never reaches this, so it cannot arm a hot switch.
func (n *Node) remoteGrant(c Caller, a capability.Action) error {
	if c.Remote && (n.rem == nil || !n.deviceHas(c.Device, a)) {
		return protocol.NewError(protocol.CodeUnauthorized, "unauthorized")
	}
	return nil
}

// hotRole is workbench when any bridge window is connected, otherwise host
// on a Molten surface. The feature must be applied or pending a restart,
// and that role's molten-login socket must be up.
func (n *Node) hotRole() (string, bool) {
	f, err := n.loadPatchFile()
	if err != nil || !f.Active("token-deliver") {
		return "", false
	}
	switch f.Status["token-deliver"] {
	case adapters.FeatureApplied, adapters.FeaturePendingRestart:
	default:
		return "", false
	}
	roles := n.moltenRoles()
	if n.br != nil && n.br.Connected() {
		return "workbench", roles["workbench"]
	}
	if n.moltenSurface() == molten.SurfaceMolten {
		return "host", roles["host"]
	}
	return "", false
}

// armHot sets Desktop.Hot only when hotRole is ready. A nil Hot leaves a
// running 3.32.25 on needs-restart, which is also what account.login and
// account.token get, because they never call armHot.
func (n *Node) armHot(d *cursoracct.Desktop) {
	if n == nil || d == nil {
		return
	}
	if _, ok := n.hotRole(); !ok {
		return
	}
	d.Hot = func(ctx context.Context, s cursoracct.Session) error {
		return n.hotDeliver(ctx, d, s)
	}
}

func (n *Node) hotEmailWait() time.Duration {
	if n != nil && n.hotEmailLimit > 0 {
		return n.hotEmailLimit
	}
	return 10 * time.Second
}

func (n *Node) hotLog(role, result string, start time.Time) {
	if n == nil || n.log == nil {
		return
	}
	n.log.Info("molten login", "role", role, "op", "session.deliver", "result", result, "ms", time.Since(start).Milliseconds())
}

type deliverPayload struct {
	Access     string  `json:"access"`
	Refresh    string  `json:"refresh"`
	Email      *string `json:"email,omitempty"`
	SignUpType string  `json:"signUpType,omitempty"`
}

func forwardPayload(s cursoracct.Session) deliverPayload {
	p := deliverPayload{Access: s.AccessToken, Refresh: s.RefreshToken}
	email := strings.TrimSpace(s.Email)
	if email == "" {
		return p
	}
	p.Email = &email
	raw := ""
	if s.Rows != nil {
		raw = s.Rows[hotRowSignUp]
	}
	p.SignUpType = cursoracct.SignUpType(raw)
	return p
}

func rollbackPayload(snap cursoracct.AuthSnap, before cursoracct.AuthSeen) deliverPayload {
	email := strings.TrimSpace(before.Email)
	return deliverPayload{
		Access:     snap.Rows[hotRowAccess].Value,
		Refresh:    snap.Rows[hotRowRefresh].Value,
		Email:      &email,
		SignUpType: cursoracct.SignUpType(before.SignUp),
	}
}

// tokensReturnable is false when sending the pair back would hand Cursor a
// device-bound or encrypted secret. TokenClass is the same classification
// the scripts refuse.
func tokensReturnable(access, refresh string) bool {
	switch adapters.TokenClass(access, refresh) {
	case adapters.ClassDeviceBound, adapters.ClassEncrypted:
		return false
	default:
		return true
	}
}

func frameBytes(payload []byte) ([]byte, error) {
	return json.Marshal(map[string]any{
		"id":      1000000000,
		"op":      "session.deliver",
		"payload": json.RawMessage(payload),
	})
}

// hotDeliver sends session.deliver and checks the login rows. Tokens stay
// in this process and in that frame. A missing reply is unsettled: the
// store may already have run, so this call does not write sqlite and does
// not send a second deliver. An explicit refusal restores the four rows.
// After an accepted write, a later failure sends the original tokens and
// email back, then writes those four rows. The email row is not one of them.
func (n *Node) hotDeliver(ctx context.Context, d *cursoracct.Desktop, s cursoracct.Session) error {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	if err := s.Check(); err != nil {
		return err
	}
	role, ok := n.hotRole()
	if !ok {
		return cursoracct.ErrNeedsRestart
	}
	if n.loginBusy() {
		n.hotLog(role, "busy", start)
		return cursoracct.ErrHotBusy
	}
	payload, err := json.Marshal(forwardPayload(s))
	if err != nil {
		return cursoracct.ErrHotFrame
	}
	wrap, err := frameBytes(payload)
	if err != nil || len(wrap) > moltenFrameMax || len(payload) > moltenFrameMax {
		return cursoracct.ErrHotFrame
	}
	snap, err := d.SnapshotAuth(ctx)
	if err != nil {
		return err
	}
	before, err := d.ObserveAuth(ctx)
	if err != nil {
		return err
	}
	if err := s.Check(); err != nil {
		return err
	}
	role, ok = n.hotRole()
	if !ok {
		return cursoracct.ErrNeedsRestart
	}
	rep, err := n.moltenCall(ctx, role, "session.deliver", payload)
	if err != nil {
		// No reply. The peer's store may already have finished: the workbench
		// writes memory and the database before it answers, and the host's
		// save writes the rows before it returns. Restoring sqlite now would
		// lose to Cursor flushing that memory back, and a second deliver on
		// this connection would cross the store that has not finished.
		n.hotLog(role, "unsettled", start)
		return cursoracct.ErrHotUnsettled
	}
	if !rep.OK {
		if rb := n.hotRestore(d, snap, before, role, false); rb != nil {
			n.hotLog(role, "unsettled", start)
			return rb
		}
		n.hotLog(role, "deliver", start)
		return cursoracct.ErrHotDeliver
	}
	if err := n.hotSettle(ctx, d, s, snap, strings.TrimSpace(before.Email), role, start); err != nil {
		if rb := n.hotRestore(d, snap, before, role, true); rb != nil {
			n.hotLog(role, "unsettled", start)
			return rb
		}
		return err
	}
	return nil
}

// hotRestore puts the previous login back. accepted means the peer already
// replied ok, so Cursor's memory has to move too: send the original tokens
// and email first, unless that pair is device-bound or encrypted, then
// write the four original rows. A failed send, a failed write, or a
// write that does not read back as the snapshot is ErrHotUnsettled.
func (n *Node) hotRestore(d *cursoracct.Desktop, snap cursoracct.AuthSnap, before cursoracct.AuthSeen, role string, accepted bool) error {
	var backErr error
	if accepted && tokensReturnable(snap.Rows[hotRowAccess].Value, snap.Rows[hotRowRefresh].Value) {
		body, err := json.Marshal(rollbackPayload(snap, before))
		if err != nil {
			backErr = err
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), moltenPollLimit)
			rep, err := n.moltenCall(ctx, role, "session.deliver", body)
			cancel()
			if err != nil || !rep.OK {
				backErr = cursoracct.ErrHotDeliver
			}
		}
	}
	writeErr := d.RestoreAuth(context.Background(), snap)
	var matchErr error
	if writeErr == nil {
		matchErr = d.AuthMatches(context.Background(), snap)
	}
	if backErr != nil || writeErr != nil || matchErr != nil {
		return cursoracct.ErrHotUnsettled
	}
	return nil
}

func (n *Node) hotSettle(ctx context.Context, d *cursoracct.Desktop, s cursoracct.Session, snap cursoracct.AuthSnap, oldEmail, role string, start time.Time) error {
	want := strings.TrimSpace(s.Email)
	deadline := time.Now().Add(n.hotEmailWait())
	var seen cursoracct.AuthSeen
	var changed bool
	for {
		var err error
		seen, err = d.ObserveAuth(ctx)
		if err != nil {
			n.hotLog(role, "check", start)
			return cursoracct.ErrHotCheck
		}
		email := strings.TrimSpace(seen.Email)
		if want != "" && email != "" && email != want && email != oldEmail {
			n.hotLog(role, "mismatch", start)
			return cursoracct.ErrHotMismatch
		}
		prev := snap.Rows[hotRowRefresh]
		changed = seen.RefreshPresent != prev.Present || (seen.RefreshPresent && seen.Refresh != prev.Value)
		if changed && (want == "" || email == want) {
			break
		}
		if !time.Now().Before(deadline) {
			if !changed {
				n.hotLog(role, "unchanged", start)
				return cursoracct.ErrHotUnchanged
			}
			n.hotLog(role, "mismatch", start)
			return cursoracct.ErrHotMismatch
		}
		timer := time.NewTimer(hotPollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			n.hotLog(role, "deliver", start)
			return cursoracct.ErrHotDeliver
		case <-timer.C:
		}
	}
	if role == "host" {
		if seen.Jkt {
			n.hotLog(role, "check", start)
			return cursoracct.ErrHotCheck
		}
		if seen.Key {
			n.hotLog(role, "dpop_key=residue", start)
		}
		return nil
	}
	if seen.Jkt || seen.Key {
		n.hotLog(role, "check", start)
		return cursoracct.ErrHotCheck
	}
	return nil
}
