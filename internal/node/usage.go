package node

import (
	"context"
	"encoding/json"
	"hash/maphash"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/kiroacct"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/usage"
)

const (
	usageFresh    = 60 * time.Second
	usageThrottle = 30 * time.Second
	usageTimeout  = 15 * time.Second
)

// usageSlot is one app's last report and the single refresh in flight.
// asked is when an upstream call last started; it is not written to disk.
type usageSlot struct {
	rep    usage.Report
	have   bool
	asked  time.Time
	flight chan struct{}
	owner  uint64 // process-local comparison only; never stored or sent
}

// Display labels are not identities: two accounts can both look like ab***.
var usageSeed = maphash.MakeSeed()

func usageOwner(email string) uint64 {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") || strings.Contains(email, "***") {
		return 0
	}
	return maphash.String(usageSeed, email)
}

// Detaching the slot drops the throttle too. A late request still owns its
// completion channel, but can no longer publish a report to the new slot.
func (n *Node) invalidateCursorUsage() {
	n.usageMu.Lock()
	delete(n.usageSlots, "cursor")
	n.usageMu.Unlock()
	n.saveUsage()
}

// usageResultLocked is also used when the previous login's flight ends
// before we have a result for the current one. Caller holds usageMu.
func (n *Node) usageResultLocked(app string) usage.Report {
	if slot := n.usageSlots[app]; slot != nil && slot.have {
		return slot.rep
	}
	return usage.Report{App: app, Error: usage.ErrUnavailable, FetchedAt: n.now().UTC()}
}

func (n *Node) registerUsage() {
	n.usageSlots = map[string]*usageSlot{}
	n.loadUsage()
	n.Handle(string(capability.UsageGet), n.usageGet)
}

// setUsageFetcher replaces one app's upstream for a test.
func (n *Node) setUsageFetcher(app string, fn func(context.Context) usage.Report) {
	n.usageMu.Lock()
	defer n.usageMu.Unlock()
	if n.usageFetch == nil {
		n.usageFetch = map[string]func(context.Context) usage.Report{}
	}
	n.usageFetch[app] = fn
}

func (n *Node) usageGet(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var in struct {
		App     string `json:"app"`
		Refresh bool   `json:"refresh"`
	}
	if err := json.Unmarshal(args, &in); err != nil || !usage.ValidApp(in.App) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "app is cursor, kiro, antigravity, codex or dsh")
	}
	return n.usageOne(in.App, in.Refresh), nil
}

// usageOne returns the cached report, or refreshes it. A report error is a
// field, not a protocol error.
func (n *Node) usageOne(app string, refresh bool) usage.Report {
	now := n.now()
	n.usageMu.Lock()
	slot := n.usageSlot(app)
	if !refresh && slot.have && now.Sub(slot.rep.FetchedAt) < usageFresh {
		rep := slot.rep
		n.usageMu.Unlock()
		return rep
	}
	if slot.flight != nil {
		ch := slot.flight
		n.usageMu.Unlock()
		select {
		case <-ch:
		case <-time.After(usageTimeout + 5*time.Second):
		}
		n.usageMu.Lock()
		rep := n.usageResultLocked(app)
		n.usageMu.Unlock()
		return rep
	}
	if slot.have && !slot.asked.IsZero() && now.Sub(slot.asked) < usageThrottle {
		rep := slot.rep
		n.usageMu.Unlock()
		return rep
	}
	slot.asked = now
	slot.flight = make(chan struct{})
	ch := slot.flight
	n.usageMu.Unlock()
	defer func() {
		n.usageMu.Lock()
		slot.flight = nil
		close(ch)
		n.usageMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), usageTimeout)
	defer cancel()
	start := time.Now()
	rep, owner := n.fetchUsage(ctx, app)
	rep = n.storeUsage(app, slot, rep, owner, n.now())
	n.log.Info("usage", "app", app, "source", rep.Source, "error", rep.Error, "reason", rep.Reason, "ms", time.Since(start).Milliseconds())
	return rep
}

func (n *Node) usageSlot(app string) *usageSlot {
	if n.usageSlots == nil {
		n.usageSlots = map[string]*usageSlot{}
	}
	s := n.usageSlots[app]
	if s == nil {
		s = &usageSlot{}
		n.usageSlots[app] = s
	}
	return s
}

// storeUsage keeps a previous report's meters, balances and plan when this
// fetch fails, along with that report's fetched_at (the last success). The
// new error and reason replace the previous ones, so a reason is not dropped
// and a stale card can say why the new read failed. A failed fetch that
// names another account keeps nothing: those numbers were not this account's.
func (n *Node) storeUsage(app string, slot *usageSlot, next usage.Report, owner uint64, now time.Time) usage.Report {
	next.App = app
	next = usage.Sanitize(next)
	n.usageMu.Lock()
	if n.usageSlots[app] != slot {
		defer n.usageMu.Unlock()
		return n.usageResultLocked(app)
	}
	kept := next
	sameAccount := next.Account == "" || next.Account == slot.rep.Account
	if app == "cursor" {
		sameAccount = owner != 0 && owner == slot.owner
	}
	if next.Error != "" && slot.have && usageHasBody(slot.rep) && sameAccount {
		kept = slot.rep
		kept.Error = next.Error
		kept.Reason = next.Reason
	} else {
		kept.FetchedAt = now.UTC()
		slot.owner = owner
	}
	kept = usage.Sanitize(kept)
	slot.rep, slot.have = kept, true
	n.usageMu.Unlock()
	n.saveUsage()
	return kept
}

func (n *Node) fetchUsage(ctx context.Context, app string) (usage.Report, uint64) {
	if app == "cursor" && n.historyHeld() {
		return usage.Report{App: app, FetchedAt: n.now(), Error: usage.ErrUnavailable}, 0
	}
	n.usageMu.Lock()
	fn := n.usageFetch[app]
	n.usageMu.Unlock()
	if fn != nil {
		rep := fn(ctx)
		return rep, usageOwner(rep.Account)
	}
	switch app {
	case "cursor":
		// Fetch masks the account before returning. Compare the owner in memory
		// before that happens, including when a dashboard request fails.
		var owner uint64
		reader := usage.Cursor{Token: func(ctx context.Context) (string, string, string) {
			access, email, fault := n.cursorAccess(ctx)
			owner = usageOwner(email)
			return access, email, fault
		}}
		rep := reader.Fetch(ctx)
		return rep, owner
	case "kiro":
		return n.fetchKiro(ctx), 0
	case "antigravity":
		return n.fetchAntigravity(ctx), 0
	case "codex":
		return n.fetchCodex(ctx), 0
	case "dsh":
		return n.fetchDSH(ctx), 0
	default:
		return usage.Report{App: app, FetchedAt: n.now(), Error: usage.ErrUnsupported}, 0
	}
}

func (n *Node) cursorAccess(ctx context.Context) (string, string, string) {
	if n.historyHeld() {
		return "", "", usage.ErrUnavailable
	}
	if testing.Testing() && n.cfg.Cursor.StateDB == "" {
		return "", "", usage.ErrNotLoggedIn
	}
	n.mu.Lock()
	path := n.historyPathLocked()
	version := n.cfg.Cursor.Version
	n.mu.Unlock()
	if version == "" {
		version = db.V3_23_12.Version
	}
	ad, ok := adapters.For(version)
	if !ok || ad.LoginMapping == nil {
		return "", "", usage.ErrUnavailable
	}
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", "", usage.ErrNotLoggedIn
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return "", "", usage.ErrUnavailable
	}
	r, err := db.Open(path, ad.LoginMapping(), nil)
	if err != nil {
		return "", "", usage.ErrUnavailable
	}
	defer r.Close()
	auth, err := r.ReadAuth(ctx)
	if err != nil || auth.AccessToken == "" {
		if err != nil {
			return "", "", usage.ErrUnavailable
		}
		return "", "", usage.ErrNotLoggedIn
	}
	switch adapters.TokenClass(auth.AccessToken, auth.RefreshToken) {
	case adapters.ClassEncrypted:
		return n.pooledCursorAccess(auth.Email, usage.ReasonEncrypted)
	case adapters.ClassDeviceBound:
		return n.pooledCursorAccess(auth.Email, usage.ReasonDeviceBound)
	}
	return auth.AccessToken, auth.Email, ""
}

// usageHasBody is a report worth keeping across a failed refresh: a success,
// or an earlier failure that still carries meters, balances or a plan.
func usageHasBody(r usage.Report) bool {
	return r.Error == "" || len(r.Meters) > 0 || len(r.Balances) > 0 || r.Plan != ""
}

// pooledCursorAccess uses a pool entry for the same email when the desktop
// copy cannot be read. The desktop fault is kept when none is usable.
func (n *Node) pooledCursorAccess(email, fault string) (string, string, string) {
	if access, ok := n.poolCursorAccess(email); ok {
		return access, email, ""
	}
	return "", email, fault
}

// poolCursorAccess reads this computer's pool without writing and without
// the mailbox. The first live Cursor entry of this email whose access token
// is plain and not yet expired wins.
func (n *Node) poolCursorAccess(email string) (string, bool) {
	email = strings.TrimSpace(email)
	if !strings.Contains(email, "@") {
		return "", false
	}
	doc, err := accounts.PoolStore(n.cfg).Peek()
	if err != nil {
		return "", false
	}
	now := time.Now()
	for _, e := range doc.Live(acctpool.AppCursor) {
		s, err := cursoracct.FromSecret(e.Secret)
		if err != nil {
			continue
		}
		if adapters.TokenClass(s.AccessToken, s.RefreshToken) != "" {
			continue
		}
		exp := s.AccessExpires()
		if exp.IsZero() || !exp.After(now) {
			continue
		}
		if !sameAccountEmail(e.Email, email) && !sameAccountEmail(s.Email, email) {
			continue
		}
		return s.AccessToken, true
	}
	return "", false
}

func sameAccountEmail(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return strings.Contains(a, "@") && strings.EqualFold(a, b)
}

func (n *Node) fetchKiro(ctx context.Context) usage.Report {
	s := n.usageKiro
	if s == nil {
		if testing.Testing() {
			return usage.Report{App: "kiro", FetchedAt: n.now(), Error: usage.ErrNotLoggedIn}
		}
		s = kiroacct.DefaultStores(n.cfg)
	}
	return usage.Kiro{
		Endpoint: s.UsageURL,
		Token: func(ctx context.Context) (usage.KiroToken, string) {
			acc, err := s.CurrentAccess(ctx)
			if err != nil {
				return usage.KiroToken{}, usage.KiroFault(err)
			}
			return usage.KiroToken{Access: acc.Access, Region: acc.Region, Profile: acc.Profile, Email: acc.Email}, ""
		},
	}.Fetch(ctx)
}

func (n *Node) fetchAntigravity(ctx context.Context) usage.Report {
	dir := n.cfg.Antigravity.DataDir
	if dir == "" {
		if testing.Testing() {
			return usage.Report{App: "antigravity", FetchedAt: n.now(), Error: usage.ErrUnavailable}
		}
		dir = n.cfg.Antigravity.Dir()
	}
	// the hub writes its discovery file under daemon/, where the host adapter reads it
	info, err := (&antigravity.Hub{Dir: filepath.Join(dir, "daemon")}).Discover()
	if err != nil || info == nil {
		// no discovery file: the app is not running, which the page can say
		return usage.Report{App: "antigravity", FetchedAt: n.now(), Error: usage.ErrUnavailable, Reason: usage.ReasonNotRunning}
	}
	client := antigravity.NewClient(info.HTTPPort, info.Token, usageTimeout)
	return usage.Antigravity{Call: client.Call}.Fetch(ctx)
}

func (n *Node) fetchCodex(ctx context.Context) usage.Report {
	home := n.cfg.Codex.Home
	if home == "" {
		if testing.Testing() && os.Getenv("CODEX_HOME") == "" {
			return usage.Report{App: "codex", FetchedAt: n.now(), Error: usage.ErrUnavailable}
		}
		home = codex.Discover(n.cfg.Codex.Home, "").Home
	}
	return usage.Codex{Home: home, Relay: n.cfg.Usage.Codex.Relay, Env: os.Getenv}.Fetch(ctx)
}

func (n *Node) fetchDSH(ctx context.Context) usage.Report {
	return usage.DSH{KeyFile: n.cfg.Usage.DSH.KeyFile}.Fetch(ctx)
}

type usageCacheFile struct {
	Apps map[string]usage.Report `json:"apps"`
}

func (n *Node) loadUsage() {
	path := n.cfg.UsageCachePath()
	fi, err := os.Lstat(path)
	if err != nil {
		return
	}
	if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || usage.GroupReadable(fi.Mode()) {
		_ = n.writeUsage(usageCacheFile{})
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var file usageCacheFile
	if json.Unmarshal(b, &file) != nil {
		return
	}
	n.usageMu.Lock()
	defer n.usageMu.Unlock()
	for app, rep := range file.Apps {
		// A masked label cannot verify which Cursor login survived a restart.
		// Only the live process can associate a report with its owner.
		if app == "cursor" || !usage.ValidApp(app) {
			continue
		}
		rep.App = app
		rep = usage.Sanitize(rep)
		n.usageSlot(app).rep = rep
		n.usageSlot(app).have = true
	}
}

func (n *Node) saveUsage() {
	// one writer at a time, so an older snapshot cannot land after a newer one
	n.usageSaveMu.Lock()
	defer n.usageSaveMu.Unlock()
	file := usageCacheFile{Apps: map[string]usage.Report{}}
	n.usageMu.Lock()
	for app, slot := range n.usageSlots {
		if slot != nil && slot.have && usage.ValidApp(app) {
			rep := usage.Sanitize(slot.rep)
			rep.App = app
			file.Apps[app] = rep
		}
	}
	n.usageMu.Unlock()
	if err := n.writeUsage(file); err != nil {
		n.log.Warn("usage cache", "error", "write")
	}
}

func (n *Node) writeUsage(file usageCacheFile) error {
	if file.Apps == nil {
		file.Apps = map[string]usage.Report{}
	}
	b, err := json.Marshal(file)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(n.cfg.UsageCachePath(), b, 0o600)
}
