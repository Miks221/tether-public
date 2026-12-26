package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/agacct"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codexacct"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/protocol"
)

// accountMu serializes switches: two at once would race on the same stores.
var (
	accountMu   sync.Mutex
	accountLive atomic.Int32
	accountFile *os.File
)

func holdAccount() bool { return holdAccountAt("") }

// holdAccountAt takes the in-process switch lock and, when path is set, the
// same file a local login uses. The file is released by releaseAccount.
func holdAccountAt(path string) bool {
	if !accountMu.TryLock() {
		return false
	}
	if path != "" {
		f, ok, err := acctlock.Try(path)
		if err != nil || !ok {
			accountMu.Unlock()
			return false
		}
		accountFile = f
	}
	accountLive.Add(1)
	return true
}

func releaseAccount() {
	accountLive.Add(-1)
	if accountFile != nil {
		acctlock.Release(accountFile)
		accountFile = nil
	}
	accountMu.Unlock()
}

func accountBusy() bool { return accountLive.Load() > 0 }

func (n *Node) registerAccounts() {
	n.Handle(string(capability.AccountList), n.accountList)
	n.Handle(string(capability.AccountSwitch), n.accountSwitch)
	n.Handle(string(capability.AccountCapture), n.accountCapture)
	n.Handle(string(capability.AccountToken), n.accountToken)
	n.Handle(string(capability.AccountPaste), n.accountPaste)
	n.registerAccountLogin()
	n.HandleLocal(actionAccountKey, n.accountKey)
}

// accountKey issues a tpk2 join code naming this computer. The nonce is
// recorded in the trust file; the code itself is never logged.
func (n *Node) accountKey(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	k, err := acctpool.LoadKey(accounts.PoolStore(n.cfg).KeyPath)
	if err != nil {
		return nil, accountError(err)
	}
	var nonce []byte
	if _, err := acctpool.UpdateTrust(n.acct.trustPath(), func(tf *acctpool.TrustFile) (bool, error) {
		got, err := tf.NewPending(n.now())
		nonce = got
		return err == nil, err
	}); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "trust file not saved")
	}
	code := acctpool.JoinCode(k, n.rem.id.Public(), nonce)
	n.log.Info("account join code issued")
	return map[string]any{"code": code}, nil
}

// cursorLoginDesktop is this computer's Cursor sign-in store. The layout is
// the configured version, otherwise the install probe, read when used.
func cursorLoginDesktop(version, dbPath string, cur Cursor, l cursoracct.Launcher) *cursoracct.Desktop {
	d := &cursoracct.Desktop{DBPath: dbPath, Launcher: l, Version: version}
	if cur != nil {
		d.Installed = cur.Version
	}
	return d
}

func (n *Node) accounts() *accounts.Service {
	s := accounts.New(n.cfg)
	s.Desktop.Changed = n.invalidateCursorUsage
	if n.cur != nil {
		s.Desktop.Installed = n.cur.Version // same probe cursor.status uses, read on each switch
	}
	if n.loginLauncher != nil {
		s.Desktop.Launcher = n.loginLauncher // tests: a process stand-in, still the one Switch and login share
	} else if l, ok := n.cur.(*launch.Launcher); ok {
		s.Desktop.Launcher = cursoracct.NewLauncher(l) // the node's own launcher: one lock with cursor.restart
	}
	if h := n.codex; h != nil && s.Codex != nil {
		s.Codex.Generating = func(context.Context) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, g := range h.gen {
				if g || h.inTether(id) {
					return true, nil
				}
			}
			return len(h.firsts) > 0, nil
		}
	}
	return s
}

func (n *Node) accountList(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		App string `json:"app"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "account.list takes {app}")
		}
	}
	if a.App != "" && !accounts.KnownApp(a.App) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "app is cursor, kiro, antigravity or codex")
	}
	v, err := n.accounts().List(ctx, a.App)
	if err != nil {
		return nil, accountError(err)
	}
	return v, nil
}

func (n *Node) accountSwitch(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var o accounts.SwitchOptions
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil || o.Key == "" || len(o.Targets) > 3 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "account.switch takes {key, app?, targets?, restart?}")
	}
	if n.accountSwitchTap != nil {
		n.accountSwitchTap(o)
	}
	if n.accountSwitchErr != nil {
		err := n.accountSwitchErr
		n.accountSwitchErr = nil
		return nil, err
	}
	if n.accountSwitchRes != nil {
		res := n.accountSwitchRes
		n.accountSwitchRes = nil
		return res, nil
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if err := n.remoteGrant(c, capability.AccountSwitch); err != nil {
		return nil, err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "another account switch is running on this computer")
	}
	defer releaseAccount()
	s := n.accounts()
	n.armHot(s.Desktop)
	res, err := s.Switch(ctx, o)
	if err != nil {
		if len(res.Targets) > 0 {
			return res, nil // per-target outcome carries the failure
		}
		return nil, accountError(err)
	}
	n.log.Info("account switched", "entry", res.Entry.ID, "app", res.Entry.App)
	return res, nil
}

// accountCapture copies this computer's current sign-in into the pool.
// The result is the pool summary: no token goes back to the caller.
func (n *Node) accountCapture(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		App  string `json:"app"`
		Note string `json:"note"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "account.capture takes {app?, note?}")
	}
	if a.App == "" {
		a.App = acctpool.AppCursor
	}
	if !accounts.KnownApp(a.App) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "app is cursor, kiro, antigravity or codex")
	}
	if len(a.Note) > 200 || strings.ContainsAny(a.Note, "\r\n") {
		return nil, protocol.NewError(protocol.CodeBadRequest, "note is at most 200 characters")
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "another account switch is running on this computer")
	}
	defer releaseAccount()
	res, err := n.accounts().Capture(ctx, a.App, a.Note)
	if err != nil {
		if errors.Is(err, cursoracct.ErrNoDesktopLogin) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "这台电脑的 Cursor 没有可读的登录")
		}
		return nil, accountError(err)
	}
	ids := make([]string, 0, len(res.Entries))
	for _, e := range res.Entries {
		ids = append(ids, e.ID)
	}
	n.log.Info("account captured", "app", a.App, "entries", ids)
	return res, nil
}

// workosSession is Cursor's cookie form user_<id>::<jwt>.
var workosSession = regexp.MustCompile(`^user_[A-Za-z0-9]+::(.+)$`)

// sessionToken is a Cursor session JWT, also accepting the cookie form.
// Anything else is empty, so a bad paste cannot be echoed by a later error.
func sessionToken(raw string) string {
	s := strings.TrimSpace(raw)
	if m := workosSession.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	if s == "" || len(s) > 8192 || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	return s
}

// accountToken signs this computer in with a Cursor session the caller
// supplies, and keeps that session in the pool. The token is not logged
// and is not part of the result.
func (n *Node) accountToken(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		AccessToken  string   `json:"access_token"`
		RefreshToken string   `json:"refresh_token,omitempty"`
		Email        string   `json:"email,omitempty"`
		Targets      []string `json:"targets,omitempty"`
		Restart      bool     `json:"restart,omitempty"`
		Text         string   `json:"text,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || len(a.Targets) > 3 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "account.token takes {access_token, refresh_token?, email?, targets?, restart?, text?}")
	}
	access := sessionToken(a.AccessToken)
	refresh := sessionToken(a.RefreshToken)
	if access == "" && strings.TrimSpace(a.Text) != "" {
		d, err := accounts.Detect(a.Text)
		if err != nil || d.App != acctpool.AppCursor {
			return nil, protocol.NewError(protocol.CodeBadRequest, "unrecognized")
		}
		access = sessionToken(d.Cursor.AccessToken)
		if refresh == "" {
			refresh = sessionToken(d.Cursor.RefreshToken)
		}
	}
	if access == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "access_token is a Cursor session token")
	}
	if a.RefreshToken != "" && refresh == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "refresh_token is a Cursor session token")
	}
	if refresh == "" {
		refresh = access
	}
	email := strings.TrimSpace(a.Email)
	if email != "" && (len(email) > 200 || strings.ContainsAny(email, " \t\r\n") || !strings.Contains(email, "@")) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "email is a mailbox address")
	}
	sess := cursoracct.Session{AccessToken: access, RefreshToken: refresh, Email: email}
	if err := sess.Check(); err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "the token is not a Cursor session")
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "another account switch is running on this computer")
	}
	defer releaseAccount()
	s := n.accounts()
	if _, err := s.List(ctx, acctpool.AppCursor); err != nil {
		return nil, accountError(err)
	}
	added, err := s.AddCursor(ctx, sess, acctpool.SourceToken, "")
	if err != nil {
		return nil, accountError(err)
	}
	if len(added.Entries) == 0 {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the sign-in was not kept")
	}
	res, err := s.Switch(ctx, accounts.SwitchOptions{
		App: acctpool.AppCursor, Key: added.Entries[0].ID, Targets: a.Targets, Restart: a.Restart,
	})
	if err != nil && len(res.Targets) == 0 {
		return nil, accountError(err)
	}
	n.log.Info("account switched from a supplied session", "entry", res.Entry.ID)
	return res, nil
}

// accountPaste classifies pasted text, writes that app's sign-in, then seals
// it. The text is not logged and is not part of the result.
func (n *Node) accountPaste(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Text    string   `json:"text"`
		Restart bool     `json:"restart,omitempty"`
		Targets []string `json:"targets,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || strings.TrimSpace(a.Text) == "" || len(a.Targets) > 3 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "account.paste takes {text, restart?, targets?}")
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if err := n.remoteGrant(c, capability.AccountPaste); err != nil {
		return nil, err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "another account switch is running on this computer")
	}
	defer releaseAccount()
	s := n.loginService()
	n.armHot(s.Desktop)
	// Paste detects the app from the input. Only a confirmed desktop write
	// followed by a relaunch or pool failure should invalidate a client card.
	written := false
	invalidate := s.Desktop.Changed
	s.Desktop.Changed = func() {
		written = true
		invalidate()
	}
	res, err := s.Paste(ctx, a.Text, a.Targets, a.Restart)
	if err != nil {
		if written {
			return nil, protocol.NewError(protocol.CodeUnavailable, "cursor-desktop-written-incomplete")
		}
		return nil, accountError(err)
	}
	n.log.Info("account pasted", "app", res.App)
	return res, nil
}

// pluginAccountAdd seals a structured sign-in. It does not switch and it
// does not write a login store. The log records the app and the entry id.
func (n *Node) pluginAccountAdd(ctx context.Context, app string, payload json.RawMessage) (string, string, error) {
	if err := n.cursorHeldError(); err != nil {
		return "", "", err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return "", "", protocol.NewError(protocol.CodeUnavailable, "another account switch is running on this computer")
	}
	defer releaseAccount()
	id, email, err := n.accounts().AddPayload(ctx, app, payload)
	if err != nil {
		return "", "", accountError(err)
	}
	n.log.Info("plugin account add", "app", app, "entry", id)
	return id, email, nil
}

// accountError maps pool errors to the protocol; messages are token-free.
func accountError(err error) error {
	switch {
	case errors.Is(err, acctpool.ErrNoKey):
		return protocol.NewError(protocol.CodeUnavailable, "this computer is not in an account pool (tether account init or join)")
	case errors.Is(err, accounts.ErrUnrecognized):
		return protocol.NewError(protocol.CodeBadRequest, "unrecognized")
	case errors.Is(err, agacct.ErrUnsupported):
		return protocol.NewError(protocol.CodeUnsupported, "unsupported")
	case errors.Is(err, agacct.ErrRunning):
		return protocol.NewError(protocol.CodeUnavailable, "running")
	case errors.Is(err, agacct.ErrStillRunning), errors.Is(err, codexacct.ErrStillRunning):
		// asked to quit and still open: nothing was written
		return protocol.NewError(protocol.CodeUnavailable, "still-running")
	case errors.Is(err, agacct.ErrNoLogin):
		return protocol.NewError(protocol.CodeUnavailable, "这台电脑的 Antigravity 没有可读的登录")
	case errors.Is(err, codexacct.ErrBusy):
		return protocol.NewError(protocol.CodeUnavailable, "busy")
	case errors.Is(err, codexacct.ErrNoLogin):
		return protocol.NewError(protocol.CodeUnavailable, "这台电脑的 Codex 没有可读的登录")
	case errors.Is(err, acctpool.ErrNotFound), errors.Is(err, acctpool.ErrAmbiguous),
		errors.Is(err, accounts.ErrBadApp), errors.Is(err, accounts.ErrBadTarget):
		return protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	case errors.Is(err, accounts.ErrEncrypted), errors.Is(err, cursoracct.ErrEncrypted):
		return protocol.NewError(protocol.CodeUnsupported, "encrypted")
	case errors.Is(err, accounts.ErrDeviceBound), errors.Is(err, cursoracct.ErrDeviceBound):
		return protocol.NewError(protocol.CodeUnsupported, "device-bound")
	case errors.Is(err, accounts.ErrNeedsRestart), errors.Is(err, cursoracct.ErrNeedsRestart):
		return protocol.NewError(protocol.CodeUnavailable, "needs-restart")
	case errors.Is(err, cursoracct.ErrHotMismatch):
		return protocol.NewError(protocol.CodeUnavailable, "failed: mismatch")
	case errors.Is(err, cursoracct.ErrHotUnchanged):
		return protocol.NewError(protocol.CodeUnavailable, "failed: unchanged")
	case errors.Is(err, cursoracct.ErrHotCheck):
		return protocol.NewError(protocol.CodeUnavailable, "failed: check")
	case errors.Is(err, cursoracct.ErrHotDeliver):
		return protocol.NewError(protocol.CodeUnavailable, "failed: deliver")
	case errors.Is(err, cursoracct.ErrHotFrame):
		return protocol.NewError(protocol.CodeUnavailable, "failed: frame")
	case errors.Is(err, cursoracct.ErrHotBusy):
		return protocol.NewError(protocol.CodeUnavailable, "failed: busy")
	case errors.Is(err, cursoracct.ErrHotUnsettled):
		return protocol.NewError(protocol.CodeUnavailable, "%s", err.Error())
	}
	return protocol.NewError(protocol.CodeUnavailable, "%s", err.Error())
}
