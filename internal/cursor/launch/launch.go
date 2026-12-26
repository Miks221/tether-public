// Package launch finds, starts, restarts and drives Cursor processes: the
// main-process test, launches with the configured workspaces (and
// --remote-debugging-port only when a debug port is configured), cursor.open
// for files and folders, and cursor:// deeplink dispatch through the OS
// protocol handler.
package launch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProcInfo is one OS process as the lister sees it.
type ProcInfo struct {
	PID, PPID int
	Exe       string // full image path when the platform provides it
	CmdLine   string
	Started   time.Time
}

// Process is a running Cursor main process.
type Process struct {
	PID     int
	Started time.Time
}

// Options configure a Launcher.
type Options struct {
	GracefulOnly bool
	Executable   string        // Cursor binary; empty = platform default
	Workspaces   []string      // opened on launch
	DebugPort    int           // --remote-debugging-port (Chromium binds it to loopback); 0 = omit
	Grace        time.Duration // graceful close before a forced one on restart; default 10 s
}

var (
	ErrBadPath = errors.New("cursor: path must be an existing absolute local path")
	ErrBadURL  = errors.New("cursor: only cursor:// deeplinks are dispatched")
)

// Launcher is safe for concurrent use; launches and restarts are serialised.
type Launcher struct {
	opt     Options
	list    func(nameHint string) ([]ProcInfo, error)
	start   func(exe string, args, env []string) (int, error)
	stop    func(ctx context.Context, pid int, grace time.Duration) error
	openURL func(u string) error
	mu      sync.Mutex
	gate    func() error // non-nil error: nothing may start Cursor now
}

// SetGate installs the check every launch, open, deeplink and restart runs
// first; an error it returns is returned as is and nothing starts.
func (l *Launcher) SetGate(g func() error) {
	l.mu.Lock()
	l.gate = g
	l.mu.Unlock()
}

func (l *Launcher) gated() error {
	if l.gate == nil {
		return nil
	}
	return l.gate()
}

// New fills defaults and wires the platform implementation.
func New(opt Options) *Launcher {
	if opt.Grace <= 0 {
		opt.Grace = 10 * time.Second
	}
	stop := terminate
	if opt.GracefulOnly {
		stop = requestExit
	}
	return &Launcher{opt: opt, list: listProcesses, start: startDetached, stop: stop, openURL: openURL}
}

// darwinBundleNames are the names Cursor's macOS bundle installs under, in
// the order DefaultExecutable looks: the official Cursor.app, and Grok
// Build.app, the name Cursor 3.32's download carries (same bundle id, same
// Cursor executable inside). Each is looked for in /Applications, then in
// ~/Applications.
var darwinBundleNames = []string{"Cursor.app", "Grok Build.app"}

var darwinAppDirs = func(home string) []string { return []string{"/Applications", filepath.Join(home, "Applications")} }

// knownExecutables lists the executables a standard install of Cursor has
// on this platform, in the order DefaultExecutable prefers them.
func knownExecutables() []string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		return []string{filepath.Join(base, "Programs", "cursor", "Cursor.exe")}
	case "darwin":
		var out []string
		for _, dir := range darwinAppDirs(home) {
			for _, name := range darwinBundleNames {
				out = append(out, filepath.Join(dir, name, "Contents", "MacOS", "Cursor"))
			}
		}
		return out
	default:
		return []string{"/usr/share/cursor/cursor"}
	}
}

// DefaultExecutable is where Cursor is installed on this platform: the
// first of knownExecutables that exists, else the first.
func DefaultExecutable() string {
	known := knownExecutables()
	for _, exe := range known {
		if isFile(exe) {
			return exe
		}
	}
	return known[0]
}

// Resolve is the executable to use for a configured one: the default when
// none is configured, and also when the configured one is a standard
// install location that is gone (Cursor.app replaced by Grok Build.app, or
// the other way round). Any other configured path is used as given.
func Resolve(configured string) string {
	if configured == "" || (isKnown(configured) && !isFile(configured)) {
		return DefaultExecutable()
	}
	return configured
}

func isKnown(exe string) bool {
	for _, k := range knownExecutables() {
		if samePath(k, exe) {
			return true
		}
	}
	return false
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// candidates are the executables Find recognises as Cursor's main process:
// every standard install when the executable in use is one, else just it.
func candidates(exe string) []string {
	if isKnown(exe) {
		return knownExecutables()
	}
	return []string{exe}
}

// AppDir is the resources/app directory that holds product.json and out/.
func AppDir(exe string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(filepath.Dir(filepath.Dir(exe)), "Resources", "app")
	}
	return filepath.Join(filepath.Dir(exe), "resources", "app")
}

// Executable is the Cursor binary in use: the configured one, resolved on
// every call (Resolve) so an install that moves between Cursor.app and
// Grok Build.app is followed while the node runs.
func (l *Launcher) Executable() string {
	if l.opt.GracefulOnly {
		return l.opt.Executable
	}
	return Resolve(l.opt.Executable)
}
func (l *Launcher) DebugPort() int { return l.opt.DebugPort }

// Version reads the installed Cursor version from product.json ("" if unknown).
func (l *Launcher) Version() string {
	raw, err := os.ReadFile(filepath.Join(AppDir(l.Executable()), "product.json"))
	if err != nil {
		return ""
	}
	var p struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return p.Version
}

// Find returns the running main process, if any.
func (l *Launcher) Find() (Process, bool, error) {
	exe := l.Executable()
	procs, err := l.list(filepath.Base(exe))
	if err != nil {
		return Process{}, false, fmt.Errorf("cursor: list processes: %w", err)
	}
	paths := candidates(exe)
	if l.opt.GracefulOnly {
		paths = []string{exe}
	}
	p, ok := mainProcessOf(procs, paths)
	return Process{PID: p.PID, Started: p.Started}, ok, nil
}

// Launch starts Cursor with the workspaces and extra arguments (and the
// debug port when one is configured), and waits until its main process is
// visible.
func (l *Launcher) Launch(ctx context.Context, extra ...string) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launchLocked(ctx, extra...)
}

func (l *Launcher) launchLocked(ctx context.Context, extra ...string) (Process, error) {
	if err := l.gated(); err != nil {
		return Process{}, err
	}
	exe := l.Executable()
	if _, err := os.Stat(exe); err != nil {
		return Process{}, fmt.Errorf("cursor: executable: %w", err)
	}
	var args []string
	if l.opt.DebugPort > 0 {
		args = append(args, "--remote-debugging-port="+strconv.Itoa(l.opt.DebugPort))
	}
	args = append(args, l.opt.Workspaces...)
	args = append(args, extra...)
	pid, err := l.start(exe, args, launchEnv())
	if err != nil {
		return Process{}, fmt.Errorf("cursor: start: %w", err)
	}
	return l.awaitMain(ctx, pid, 15*time.Second)
}

// awaitMain waits for a main process after starting pid. A started process
// that exits without one appearing ends the wait early (a forwarding second
// instance returns the existing main process instead). pid 0 is a launch
// whose process is not known (macOS LaunchServices).
func (l *Launcher) awaitMain(ctx context.Context, pid int, limit time.Duration) (Process, error) {
	deadline := time.Now().Add(limit)
	for {
		p, ok, err := l.Find()
		if err == nil && ok {
			return p, nil
		}
		if err == nil && pid > 0 && !alive(pid) {
			return Process{PID: pid}, fmt.Errorf("cursor: started pid %d exited without a main process", pid)
		}
		if time.Now().After(deadline) {
			return Process{PID: pid}, fmt.Errorf("cursor: started pid %d but no main process appeared", pid)
		}
		select {
		case <-ctx.Done():
			return Process{PID: pid}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Restart closes the running main process (gracefully first) and launches a
// new one.
func (l *Launcher) Restart(ctx context.Context) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.gated(); err != nil {
		return Process{}, err
	}
	p, ok, err := l.Find()
	if err != nil {
		return Process{}, err
	}
	if ok {
		if err := l.stop(ctx, p.PID, l.opt.Grace); err != nil {
			return Process{}, fmt.Errorf("cursor: stop: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return Process{}, err
	}
	return l.launchLocked(ctx)
}

// RestartWith closes the running main process (gracefully first), runs
// between while no Cursor is running, and launches Cursor again when it was
// running before. A failing between still relaunches Cursor.
func (l *Launcher) RestartWith(ctx context.Context, between func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.gated(); err != nil {
		return err
	}
	p, ok, err := l.Find()
	if err != nil {
		return err
	}
	if ok {
		if err := l.stop(ctx, p.PID, l.opt.Grace); err != nil {
			return fmt.Errorf("cursor: stop: %w", err)
		}
	}
	berr := between()
	if ok {
		if _, err := l.launchLocked(ctx); err != nil && berr == nil {
			return err
		}
	}
	return berr
}

// Open shows a file or folder in Cursor: handed to the running instance, or
// launched with it when Cursor is not running.
func (l *Launcher) Open(ctx context.Context, path string) error {
	if err := CheckOpenPath(path); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.gated(); err != nil {
		return err
	}
	_, running, err := l.Find()
	if err != nil {
		return err
	}
	if !running {
		_, err := l.launchLocked(ctx, path)
		return err
	}
	if _, err := l.start(l.Executable(), []string{path}, launchEnv()); err != nil {
		return fmt.Errorf("cursor: open: %w", err)
	}
	return nil
}

// OpenURL dispatches a cursor:// deeplink through the OS protocol handler.
func (l *Launcher) OpenURL(_ context.Context, u string) error {
	if err := CheckDeeplink(u); err != nil {
		return err
	}
	l.mu.Lock()
	err := l.gated()
	l.mu.Unlock()
	if err != nil {
		return err
	}
	if err := l.openURL(u); err != nil {
		return fmt.Errorf("cursor: dispatch deeplink: %w", err)
	}
	return nil
}

// CheckOpenPath accepts only existing absolute local paths. Network paths are
// refused: opening \\host\share would make Windows authenticate to that host.
func CheckOpenPath(p string) error {
	if p == "" || strings.ContainsAny(p, "\x00\r\n") || strings.HasPrefix(p, "-") {
		return ErrBadPath
	}
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") || strings.HasPrefix(p, `/\`) || strings.HasPrefix(p, `\/`) {
		return ErrBadPath
	}
	if !filepath.IsAbs(p) {
		return ErrBadPath
	}
	if _, err := os.Stat(p); err != nil {
		return ErrBadPath
	}
	return nil
}

// CheckDeeplink accepts cursor://<host>/... URLs without whitespace or
// control characters.
func CheckDeeplink(u string) error {
	if !strings.HasPrefix(u, "cursor://") || len(u) > 32<<10 || strings.ContainsAny(u, " \t\r\n\x00") {
		return ErrBadURL
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "cursor" || parsed.Host == "" {
		return ErrBadURL
	}
	return nil
}

// MainProcess picks Cursor's main process: the given executable, not a
// --type= child, not a --open-url forwarder, not parented by another Cursor
// process; the oldest one wins.
func MainProcess(procs []ProcInfo, exe string) (ProcInfo, bool) {
	return mainProcessOf(procs, []string{exe})
}

// mainProcessOf is MainProcess for a process running any of exes.
func mainProcessOf(procs []ProcInfo, exes []string) (ProcInfo, bool) {
	byPID := make(map[int]ProcInfo, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	anyExe := func(p ProcInfo) bool {
		for _, exe := range exes {
			if isExe(p, exe) {
				return true
			}
		}
		return false
	}
	var best ProcInfo
	found := false
	for _, p := range procs {
		if !anyExe(p) || strings.Contains(p.CmdLine, "--type=") || strings.Contains(p.CmdLine, "--open-url") {
			continue
		}
		if parent, ok := byPID[p.PPID]; ok && parent.PID != p.PID && anyExe(parent) {
			continue
		}
		if !found || earlier(p, best) {
			best, found = p, true
		}
	}
	return best, found
}

func earlier(a, b ProcInfo) bool {
	if !a.Started.IsZero() && !b.Started.IsZero() && !a.Started.Equal(b.Started) {
		return a.Started.Before(b.Started)
	}
	return a.PID < b.PID
}

func isExe(p ProcInfo, exe string) bool {
	if p.Exe != "" {
		return samePath(p.Exe, exe)
	}
	c := p.CmdLine
	return c == exe || strings.HasPrefix(c, exe+" ") || c == `"`+exe+`"` || strings.HasPrefix(c, `"`+exe+`" `)
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" || (len(a) > 1 && a[1] == ':') {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// launchEnv is this process's environment without variables that would turn
// Cursor into a plain Node.js runtime.
func launchEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, "ELECTRON_RUN_AS_NODE") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// Alive reports whether a process with this pid is running.
func Alive(pid int) bool { return alive(pid) }

func waitExit(ctx context.Context, pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for alive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return true
}
