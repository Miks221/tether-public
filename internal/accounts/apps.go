package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/agacct"
	"github.com/Miks221/tether-public/internal/codexacct"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/kiroacct"
)

// AppRow is one sign-in in the list, without credentials.
type AppRow struct {
	ID     string `json:"id,omitempty"`
	Email  string `json:"email,omitempty"`
	Health string `json:"health"`
}

// AppView is one app's current sign-in and the pool entries for it.
type AppView struct {
	Current *AppRow  `json:"current,omitempty"`
	Entries []AppRow `json:"entries"`
}

// PasteResult is what account.paste returns. It never carries a token.
type PasteResult struct {
	App     string   `json:"app"`
	Email   string   `json:"email,omitempty"`
	Targets []string `json:"targets,omitempty"`
	Note    string   `json:"note,omitempty"`
}

// codexNoRestart is the restart hook used while tests run. It never quits
// or opens Codex.
type codexNoRestart struct{}

func (codexNoRestart) Prepare(context.Context) error { return codexacct.ErrNoRestart }
func (codexNoRestart) Quit(context.Context) error    { return codexacct.ErrNoRestart }
func (codexNoRestart) Open(context.Context) error    { return codexacct.ErrNoRestart }

func (s *Service) fillApps(ctx context.Context, doc acctpool.Doc, app string, v *View) {
	names := []string{acctpool.AppCursor, acctpool.AppKiro, acctpool.AppAntigravity, acctpool.AppCodex}
	if app != "" {
		names = []string{app}
	}
	v.Apps = map[string]AppView{}
	for _, name := range names {
		card := AppView{Entries: []AppRow{}}
		for _, e := range doc.Live(name) {
			card.Entries = append(card.Entries, rowOf(e))
		}
		if cur, id := s.currentRow(ctx, doc, name, v); cur != nil {
			card.Current = cur
			if id != "" {
				switch name {
				case acctpool.AppAntigravity:
					v.Active.Antigravity = id
				case acctpool.AppCodex:
					v.Active.Codex = id
				}
			}
		}
		v.Apps[name] = card
	}
}

func (s *Service) currentRow(ctx context.Context, doc acctpool.Doc, app string, v *View) (*AppRow, string) {
	switch app {
	case acctpool.AppCursor:
		if row, id := rowByID(doc, v.Active.CursorDesktop); row != nil {
			return row, id
		}
		if row := v.here[app]; row != nil {
			return row, ""
		}
		return rowByID(doc, v.Active.CursorCLI)
	case acctpool.AppKiro:
		if row := v.here[app]; row != nil && v.Active.Kiro == "" {
			return row, ""
		}
		return rowByID(doc, v.Active.Kiro)
	case acctpool.AppAntigravity:
		return s.agCurrent(ctx, doc)
	case acctpool.AppCodex:
		return s.codexCurrent(ctx, doc)
	default:
		return nil, ""
	}
}

func rowByID(doc acctpool.Doc, id string) (*AppRow, string) {
	if id == "" {
		return nil, ""
	}
	e, err := doc.Find("", id)
	if err != nil {
		return nil, ""
	}
	row := rowOf(e)
	return &row, e.ID
}

func (s *Service) agCurrent(ctx context.Context, doc acctpool.Doc) (*AppRow, string) {
	if s == nil || s.Ag == nil {
		return nil, ""
	}
	a, err := s.Ag.Peek(ctx) // a listing: the keychain is not opened for every page load
	if err != nil || strings.TrimSpace(a.RefreshToken) == "" {
		return nil, ""
	}
	ident := a.Email
	if ident == "" {
		ident = "rt:" + a.RefreshToken
	}
	row := AppRow{ID: acctpool.EntryID(acctpool.AppAntigravity, ident), Email: emailOrEmpty(a.Email), Health: "unknown"}
	if exp, ok := agExpiry(a); ok && !exp.After(s.now()) {
		row.Health = "expired"
	}
	if e, err := doc.Find(acctpool.AppAntigravity, row.ID); err == nil {
		got := rowOf(e)
		return &got, e.ID
	}
	return &row, ""
}

func (s *Service) codexCurrent(ctx context.Context, doc acctpool.Doc) (*AppRow, string) {
	if s == nil || s.Codex == nil || s.Codex.Home == "" {
		return nil, ""
	}
	raw, _, _, err := s.Codex.Capture(ctx)
	if err != nil {
		return nil, ""
	}
	show, ident := codexacct.Identity(raw)
	if ident == "" {
		return nil, ""
	}
	row := AppRow{ID: acctpool.EntryID(acctpool.AppCodex, ident), Email: emailOrEmpty(show), Health: "unknown"}
	if e, err := doc.Find(acctpool.AppCodex, row.ID); err == nil {
		got := rowOf(e)
		return &got, e.ID
	}
	return &row, ""
}

func rowOf(e acctpool.Entry) AppRow {
	return AppRow{ID: e.ID, Email: e.Email, Health: rowHealth(e.Health)}
}

func rowHealth(h *acctpool.Health) string {
	if h == nil {
		return "unknown"
	}
	switch h.Status {
	case "ok", "expired", "rejected", "unknown":
		return h.Status
	default:
		return "unknown"
	}
}

// Paste classifies text, writes that app's sign-in on this computer, then
// seals it into the pool. A failed write leaves the pool unchanged.
func (s *Service) Paste(ctx context.Context, text string, targets []string, restart bool) (PasteResult, error) {
	d, err := Detect(text)
	if err != nil {
		return PasteResult{}, err
	}
	if _, _, err := s.Pool.Load(ctx); err != nil {
		return PasteResult{}, err
	}
	switch d.App {
	case acctpool.AppAntigravity:
		return s.pasteAntigravity(ctx, d, restart)
	case acctpool.AppCodex:
		return s.pasteCodex(ctx, d, restart)
	case acctpool.AppCursor:
		return s.pasteCursor(ctx, d, targets, restart)
	case acctpool.AppKiro:
		return s.pasteKiro(ctx, d, targets)
	default:
		return PasteResult{}, ErrUnrecognized
	}
}

func (s *Service) pasteAntigravity(ctx context.Context, d Detected, restart bool) (PasteResult, error) {
	a, err := agAccount(d.Raw)
	if err != nil {
		return PasteResult{}, ErrUnrecognized
	}
	if s.Ag == nil {
		return PasteResult{}, agacct.ErrUnsupported
	}
	note, err := s.Ag.Write(ctx, a, restart)
	if err != nil {
		return PasteResult{}, err
	}
	if _, err := s.put(ctx, []acctpool.Entry{agEntry(a, d.Raw, acctpool.SourcePaste, "")}); err != nil {
		return PasteResult{}, err
	}
	return PasteResult{App: d.App, Email: emailOrEmpty(a.Email), Targets: []string{"login"}, Note: note}, nil
}

func (s *Service) pasteCodex(ctx context.Context, d Detected, restart bool) (PasteResult, error) {
	if s.Codex == nil {
		return PasteResult{}, codexacct.ErrNotPrivate
	}
	// before the write: text with no account in it must not replace auth.json
	e, err := codexEntry(d.Raw, acctpool.SourcePaste, "")
	if err != nil {
		return PasteResult{}, err
	}
	note, err := s.Codex.Write(ctx, d.Raw, restart)
	if err != nil {
		return PasteResult{}, err
	}
	if _, err := s.put(ctx, []acctpool.Entry{e}); err != nil {
		return PasteResult{}, err
	}
	return PasteResult{App: d.App, Email: e.Email, Targets: []string{"login"}, Note: note}, nil
}

func (s *Service) pasteCursor(ctx context.Context, d Detected, targets []string, restart bool) (PasteResult, error) {
	sess := d.Cursor
	if sess.RefreshToken == "" {
		sess.RefreshToken = sess.AccessToken
	}
	e, err := s.cursorEntry(ctx, sess, acctpool.SourcePaste, "")
	if err != nil {
		return PasteResult{}, err
	}
	res, err := s.switchCursor(ctx, e, SwitchOptions{Targets: targets, Restart: restart}, Switched{})
	if !applied(res.Targets) {
		if err != nil {
			return PasteResult{}, err
		}
		return PasteResult{}, errors.New("accounts: nothing was written")
	}
	if _, err := s.put(ctx, []acctpool.Entry{e}); err != nil {
		return PasteResult{}, err
	}
	return PasteResult{App: acctpool.AppCursor, Email: emailOrEmpty(e.Email), Targets: targetNames(res.Targets)}, nil
}

func (s *Service) pasteKiro(ctx context.Context, d Detected, targets []string) (PasteResult, error) {
	if len(d.Kiro) != 1 {
		var es []acctpool.Entry
		for _, x := range d.Kiro {
			es = append(es, kiroEntry(x, acctpool.SourcePaste, "", ""))
		}
		added, err := s.put(ctx, es)
		if err != nil {
			return PasteResult{}, err
		}
		email := ""
		if len(added.Entries) == 1 {
			email = emailOrEmpty(added.Entries[0].Email)
		}
		return PasteResult{App: acctpool.AppKiro, Email: email}, nil
	}
	if s.Kiro == nil {
		return PasteResult{}, errors.New("accounts: kiro is not configured")
	}
	var rotated *kiroacct.Export
	res, err := s.Kiro.Switch(ctx, kiroacct.Options{
		Text:      string(d.Kiro[0].Raw),
		Targets:   targets,
		Refreshed: func(x kiroacct.Export) { rotated = &x },
	})
	outTargets := make([]TargetResult, 0, len(res.Targets))
	for _, t := range res.Targets {
		outTargets = append(outTargets, TargetResult{Target: t.Target, Action: t.Action, Reason: t.Reason})
	}
	if !applied(outTargets) {
		if err != nil {
			return PasteResult{}, err
		}
		return PasteResult{}, errors.New("accounts: nothing was written")
	}
	x := d.Kiro[0]
	if rotated != nil {
		x = *rotated
	}
	added, perr := s.put(ctx, []acctpool.Entry{kiroEntry(x, acctpool.SourcePaste, "", "")})
	if perr != nil {
		return PasteResult{}, perr
	}
	email := ""
	if len(added.Entries) > 0 {
		email = emailOrEmpty(added.Entries[0].Email)
	}
	return PasteResult{App: acctpool.AppKiro, Email: email, Targets: targetNames(outTargets)}, nil
}

// AddPayload seals one structured sign-in into the pool. It does not switch
// this computer and it does not write the keychain or auth.json.
func (s *Service) AddPayload(ctx context.Context, app string, payload json.RawMessage) (string, string, error) {
	if !KnownApp(app) {
		return "", "", ErrBadApp
	}
	raw, err := trimPayload(payload)
	if err != nil {
		return "", "", err
	}
	if _, _, err := s.Pool.Load(ctx); err != nil {
		return "", "", err
	}
	var entries []acctpool.Entry
	switch app {
	case acctpool.AppAntigravity:
		a, err := agAccount(raw)
		if err != nil {
			return "", "", ErrUnrecognized
		}
		entries = []acctpool.Entry{agEntry(a, raw, acctpool.SourcePlugin, "")}
	case acctpool.AppCodex:
		if _, ok := detectCodex(string(raw)); !ok {
			return "", "", ErrUnrecognized
		}
		e, err := codexEntry(raw, acctpool.SourcePlugin, "")
		if err != nil {
			return "", "", err
		}
		entries = []acctpool.Entry{e}
	case acctpool.AppKiro:
		xs := kiroacct.Exports(string(raw))
		if len(xs) == 0 {
			return "", "", ErrUnrecognized
		}
		for _, x := range xs {
			entries = append(entries, kiroEntry(x, acctpool.SourcePlugin, "", ""))
		}
	case acctpool.AppCursor:
		var body struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			Email   string `json:"email"`
		}
		if json.Unmarshal(raw, &body) != nil || strings.TrimSpace(body.Access) == "" {
			return "", "", ErrUnrecognized
		}
		if body.Refresh == "" {
			body.Refresh = body.Access
		}
		e, err := s.cursorEntry(ctx, cursoracct.Session{AccessToken: body.Access, RefreshToken: body.Refresh, Email: body.Email}, acctpool.SourcePlugin, "")
		if err != nil {
			return "", "", err
		}
		entries = []acctpool.Entry{e}
	default:
		return "", "", ErrBadApp
	}
	added, err := s.put(ctx, entries)
	if err != nil {
		return "", "", err
	}
	if len(added.Entries) == 0 {
		return "", "", errors.New("accounts: the sign-in was not kept")
	}
	return added.Entries[0].ID, emailOrEmpty(added.Entries[0].Email), nil
}

func agEntry(a agacct.Account, raw []byte, source, note string) acctpool.Entry {
	ident := a.Email
	if ident == "" {
		ident = "rt:" + a.RefreshToken
	}
	e := acctpool.Entry{
		ID: acctpool.EntryID(acctpool.AppAntigravity, ident), App: acctpool.AppAntigravity,
		Email: emailOrEmpty(a.Email), Source: source, Note: note,
		Secret: append(json.RawMessage(nil), raw...),
	}
	if exp, ok := agExpiry(a); ok {
		t := exp
		e.Expires = &t
	}
	return e
}

func agExpiry(a agacct.Account) (time.Time, bool) {
	if !a.Expired.IsZero() {
		return a.Expired.UTC(), true
	}
	if a.Timestamp > 0 && a.ExpiresIn > 0 {
		ts := a.Timestamp
		if ts > 1_000_000_000_000 {
			ts /= 1000
		}
		return time.Unix(ts, 0).UTC().Add(time.Duration(a.ExpiresIn) * time.Second), true
	}
	return time.Time{}, false
}

func antigravitySecret(a agacct.Account) []byte {
	m := map[string]any{"type": acctpool.AppAntigravity, "refresh_token": a.RefreshToken}
	if a.AccessToken != "" {
		m["access_token"] = a.AccessToken
	}
	if emailOrEmpty(a.Email) != "" {
		m["email"] = a.Email
	}
	if !a.Expired.IsZero() {
		m["expired"] = a.Expired.UTC().Format(time.RFC3339)
	}
	if a.ExpiresIn > 0 {
		m["expires_in"] = a.ExpiresIn
	}
	b, err := json.Marshal(m)
	if err != nil {
		return []byte(`{"type":"antigravity"}`)
	}
	return b
}

func codexEntry(raw []byte, source, note string) (acctpool.Entry, error) {
	show, ident := codexacct.Identity(raw)
	if ident == "" {
		return acctpool.Entry{}, ErrUnrecognized
	}
	return acctpool.Entry{
		ID: acctpool.EntryID(acctpool.AppCodex, ident), App: acctpool.AppCodex,
		Email: emailOrEmpty(show), Source: source, Note: note,
		Secret: append(json.RawMessage(nil), raw...),
	}, nil
}

func applied(ts []TargetResult) bool {
	for _, t := range ts {
		if t.Action == "written" || t.Action == "skipped" {
			return true
		}
	}
	return false
}

func targetNames(ts []TargetResult) []string {
	var out []string
	for _, t := range ts {
		if t.Action == "written" || t.Action == "skipped" {
			out = append(out, t.Target)
		}
	}
	return out
}
