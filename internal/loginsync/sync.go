package loginsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const maxReceipts = 256

type record struct {
	Expires time.Time `json:"source_expires_at,omitzero"`
	Hash    string    `json:"last_source_sha256"`
	Target  string    `json:"target"`
	At      time.Time `json:"at"`
	Written []receipt `json:"written,omitempty"`
}

type receipt struct {
	Expires time.Time `json:"source_expires_at,omitzero"`
	Hash    string    `json:"last_source_sha256"`
	Target  string    `json:"target"`
	At      time.Time `json:"at"`
}

func (r record) contains(hash, target string) bool {
	if r.Hash == hash && samePath(r.Target, target) {
		return true
	}
	for _, v := range r.Written {
		if v.Hash == hash && samePath(v.Target, target) {
			return true
		}
	}
	return false
}

type journal map[string]record

func (m *Manager) statePath() string { return filepath.Join(m.cfg.Paths.State, "login-sync.json") }

func sourceHash(c credentials) string {
	sum := sha256.Sum256([]byte(c.access))
	return hex.EncodeToString(sum[:])
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, _ = filepath.Abs(a)
	b, _ = filepath.Abs(b)
	if x, e := filepath.EvalSymlinks(filepath.Dir(a)); e == nil {
		a = filepath.Join(x, filepath.Base(a))
	}
	if x, e := filepath.EvalSymlinks(filepath.Dir(b)); e == nil {
		b = filepath.Join(x, filepath.Base(b))
	}
	if a == b || (runtime.GOOS == "windows" && strings.EqualFold(a, b)) {
		return true
	}
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && os.SameFile(x, y)
}

func loadJournal(p string) (journal, error) {
	b, err := readFile(p)
	if os.IsNotExist(err) {
		return journal{}, nil
	}
	if err != nil {
		return nil, errStore
	}
	var j journal
	if json.Unmarshal(b, &j) != nil || j == nil {
		return nil, errStore
	}
	return j, nil
}

// pruneJournal retains at most 256 receipts per app, including the latest.
// Legacy receipts have unknown expiry and still count toward the limit.
func pruneJournal(j journal, now time.Time) {
	for app, r := range j {
		all := append([]receipt(nil), r.Written...)
		if r.Hash != "" {
			all = append(all, receipt{Hash: r.Hash, Target: r.Target, At: r.At, Expires: r.Expires})
		}
		kept := all[:0]
		for _, v := range all {
			if v.Expires.IsZero() || !v.Expires.Before(now.Add(-24*time.Hour)) {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			delete(j, app)
			continue
		}
		sort.SliceStable(kept, func(i, k int) bool { return kept[i].At.Before(kept[k].At) })
		if len(kept) > maxReceipts {
			kept = kept[len(kept)-maxReceipts:]
		}
		last := kept[len(kept)-1]
		j[app] = record{Hash: last.Hash, Target: last.Target, At: last.At, Expires: last.Expires, Written: kept[:len(kept)-1]}
	}
}

func saveJournal(p string, j journal, now time.Time) error {
	pruneJournal(j, now)
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return errStore
	}
	if len(b) > maxStoreSize {
		return errStore
	}
	if fsutil.WriteFileAtomic(p, b, 0600) != nil {
		return errStore
	}
	return nil
}

// targetFor preserves every valid account when stale CLI formats coexist.
func targetFor(source, target credentials, now time.Time) credentials {
	candidates := append([]credentials{target}, target.alternatives...)
	// A valid different account always wins, even beside an unknown format.
	for _, c := range candidates {
		if c.valid(now) && c.identity != source.identity {
			return c
		}
	}
	for _, c := range candidates {
		if c.problem == TargetUnrecognized {
			return c
		}
	}
	selected := target
	for _, c := range candidates {
		if c.valid(now) || (!selected.valid(now) && c.expires.After(selected.expires)) {
			selected = c
		}
	}
	return selected
}

func decide(app application, source, target credentials, j journal, opt Options, now time.Time) Result {
	target = targetFor(source, target, now)
	r := Result{App: app.name, Action: Skipped, DryRun: opt.DryRun, SourceExp: timePtr(source.expires), TargetExp: timePtr(target.expires)}
	switch {
	case !app.enabled:
		r.Reason = Disabled
	case source.problem == UnsupportedStore:
		r.Action = Error
		r.Reason = UnsupportedStore
	case source.sourceReason(now) != "":
		r.Reason = source.sourceReason(now)
	case app.unsupported:
		r.Action = Error
		r.Reason = UnsupportedStore
	case target.valid(now) && source.identity != target.identity && !opt.Force:
		r.Reason = DifferentAccount
	case target.problem == TargetUnrecognized && !opt.Force:
		r.Reason = TargetUnrecognized
	case j[app.name].contains(sourceHash(source), app.target):
		r.Reason = AlreadyWritten
	case !target.valid(now):
		r.Action = Written
	case source.identity != target.identity:
		r.Action = Written // Force is checked above.
	case source.expires.After(target.expires) && (app.name == "cursor" || source.access != target.access || source.refresh != target.refresh):
		r.Action = Written
	default:
		r.Reason = UpToDate
	}
	return r
}

func errorResult(a application, opt Options, source, target credentials, reason string) Result {
	return Result{App: a.name, Action: Error, Reason: reason, DryRun: opt.DryRun, SourceExp: timePtr(source.expires), TargetExp: timePtr(target.expires)}
}

func (m *Manager) inspect(ctx context.Context, a application, opt Options) (Result, credentials, credentials) {
	var source, target credentials
	if !a.enabled {
		return decide(a, source, target, nil, opt, m.now()), source, target
	}
	var err error
	source, err = a.store.ReadDesktop(ctx)
	if err != nil {
		return errorResult(a, opt, source, target, StoreReadFailed), source, target
	}
	if source.sourceReason(m.now()) != "" || a.unsupported {
		return decide(a, source, target, nil, opt, m.now()), source, target
	}
	if m.conflict(a, source) {
		return errorResult(a, opt, source, target, StoreConflict), source, target
	}
	target, err = a.store.ReadCLI(ctx)
	if err != nil {
		reason := StoreReadFailed
		if errors.Is(err, errUninitialized) {
			reason = CLIStoreUninitialized
		}
		return errorResult(a, opt, source, target, reason), source, target
	}
	j, err := loadJournal(m.statePath())
	if err != nil {
		return errorResult(a, opt, source, target, StateReadFailed), source, target
	}
	return decide(a, source, target, j, opt, m.now()), source, target
}

func (m *Manager) conflict(a application, source credentials) bool {
	for _, other := range m.apps {
		if a.name != other.name && samePath(a.target, other.target) {
			return true
		}
		for _, dest := range []string{a.target, m.statePath(), m.statePath() + ".lock"} {
			if samePath(dest, other.desktop) || samePath(dest, source.registrationPath) {
				return true
			}
		}
	}
	return samePath(a.target, m.statePath()) || samePath(a.target, m.statePath()+".lock")
}

// Sync runs the same decision engine used by the background loop and status.
func (m *Manager) Sync(ctx context.Context, opt Options) []Result {
	return m.sync(ctx, opt, false)
}

func (m *Manager) sync(ctx context.Context, opt Options, enabledOnly bool) []Result {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Result
	for _, a := range m.apps {
		if (enabledOnly && !a.enabled) || (opt.App != "" && opt.App != a.name) {
			continue
		}
		opctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, source, target := m.inspect(opctx, a, opt)
		if r.Action == Written && m.conflict(a, source) {
			r = errorResult(a, opt, source, target, StoreConflict)
		}
		if r.Action == Written && !opt.DryRun {
			r = m.write(opctx, a, opt, source, target)
		}
		cancel()
		m.logResult(r)
		out = append(out, r)
	}
	return out
}

func (m *Manager) write(ctx context.Context, a application, opt Options, source, target credentials) Result {
	release, err := lockJournal(ctx, m.statePath()+".lock")
	if err != nil {
		return errorResult(a, opt, source, target, StateWriteFailed)
	}
	defer release()
	// Re-read after acquiring the cross-process lock: node and CLI can race.
	r, source, target := m.inspect(ctx, a, opt)
	if r.Action != Written {
		return r
	}
	if m.conflict(a, source) {
		return errorResult(a, opt, source, target, StoreConflict)
	}
	j, err := loadJournal(m.statePath())
	if err != nil {
		return errorResult(a, opt, source, target, StateReadFailed)
	}
	old, had := j[a.name]
	// Reserve before touching the CLI. A crash can conservatively skip this
	// source, but cannot silently log the user back in after a successful write.
	history := append([]receipt(nil), old.Written...)
	if had && old.Hash != "" {
		history = append(history, receipt{Hash: old.Hash, Target: old.Target, At: old.At, Expires: old.Expires})
	}
	j[a.name] = record{Hash: sourceHash(source), Target: a.target, At: m.now(), Expires: source.expires, Written: history}
	if saveJournal(m.statePath(), j, m.now()) != nil {
		return errorResult(a, opt, source, target, StateWriteFailed)
	}
	err = a.store.WriteCLI(ctx, source, func(current credentials) bool {
		prior := journal{}
		if had {
			prior[a.name] = old
		}
		r = decide(a, source, current, prior, opt, m.now())
		return r.Action == Written
	})
	if err != nil {
		if had {
			j[a.name] = old
		} else {
			delete(j, a.name)
		}
		if saveJournal(m.statePath(), j, m.now()) != nil {
			return errorResult(a, opt, source, target, StateWriteFailed)
		}
		if errors.Is(err, errChanged) {
			r, _, _ = m.inspect(ctx, a, opt)
			// The new state may still need a write; leave it for the next attempt.
			if r.Action == Written {
				return errorResult(a, opt, source, target, StoreWriteFailed)
			}
			return r
		}
		reason := StoreWriteFailed
		if errors.Is(err, errUninitialized) {
			reason = CLIStoreUninitialized
		}
		return errorResult(a, opt, source, target, reason)
	}
	return r
}

func (m *Manager) logResult(r Result) {
	previous, seen := m.lastResult[r.App]
	m.lastResult[r.App] = r
	if r.Action == Skipped && seen && previous.Action == r.Action && previous.Reason == r.Reason {
		return
	}
	if r.Action == Error {
		key := r.App + ":" + r.Reason
		now := m.now()
		if at, ok := m.errorAt[key]; ok && now.Sub(at) < 10*time.Minute {
			return
		}
		m.errorAt[key] = now
	}
	attrs := []any{"app", r.App, "action", r.Action, "reason", r.Reason, "source_exp", r.SourceExp, "target_exp", r.TargetExp}
	if r.DryRun {
		attrs = append(attrs, "dry_run", true)
	}
	if r.Action == Error {
		m.log.Warn("login_sync", attrs...)
	} else {
		m.log.Info("login_sync", attrs...)
	}
}

// Run returns immediately without opening stores when every app is disabled.
func (m *Manager) Run(ctx context.Context) {
	if !m.cfg.LoginSync.Enabled() {
		return
	}
	interval := m.cfg.LoginSync.Every()
	if interval < 10*time.Second {
		interval = 10 * time.Second
	}
	m.runEvery(ctx, interval)
}

func (m *Manager) runEvery(ctx context.Context, interval time.Duration) {
	if !m.cfg.LoginSync.Enabled() || ctx.Err() != nil {
		return
	}
	round := func() {
		if m.Paused == nil || !m.Paused() {
			m.sync(ctx, Options{}, true)
		}
	}
	round()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			round()
		}
	}
}
