// Package daemon is the watchdog that keeps `tether node` alive: it starts
// the node, restarts it when the process exits or its heartbeat file goes
// stale, and backs off exponentially between restarts. The restarted node is
// told why (--restarted exit|stale|start-failed) and records node.restarted.
package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Miks221/tether-public/internal/update"
)

// Options configure the watchdog; zero durations take the defaults.
type Options struct {
	Command    []string      // node argv, executable first
	Heartbeat  string        // file the node rewrites every few seconds
	Stale      time.Duration // restart when the daemon has not seen the heartbeat change for this long; default 30 s
	Check      time.Duration // supervision tick; default 1 s
	MinBackoff time.Duration // first delay before a restart; default 1 s
	MaxBackoff time.Duration // cap of the doubling delay; default 60 s
	StableRun  time.Duration // a node up this long resets the backoff; default 2 min
	Logger     *slog.Logger
	Output     io.Writer // node stdout / stderr; default discarded
	// Binary is the file an update swaps. Default is Command[0]. Tests point
	// it at a temp file so a rollback never touches the test binary.
	Binary string
	// UpdateState is update.json. Default is beside Heartbeat.
	UpdateState string
	// Replace stands in for re-execing this process. Tests set it; the
	// real daemon calls update.Replace.
	Replace func() error
	// CrashWindow is how long three exits must fit in before a pending
	// update rolls back. An exit 78 counts only before StableRun.
	// Default 2 min.
	CrashWindow time.Duration
}

// Daemon supervises one node process at a time.
type Daemon struct {
	opt         Options
	log         *slog.Logger
	crashes     []time.Time
	crashSerial int64
}

func New(opt Options) *Daemon {
	if opt.Stale <= 0 {
		opt.Stale = 30 * time.Second
	}
	if opt.Check <= 0 {
		opt.Check = time.Second
	}
	if opt.MinBackoff <= 0 {
		opt.MinBackoff = time.Second
	}
	if opt.MaxBackoff <= 0 {
		opt.MaxBackoff = time.Minute
	}
	if opt.StableRun <= 0 {
		opt.StableRun = 2 * time.Minute
	}
	if opt.Output == nil {
		opt.Output = io.Discard
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &Daemon{opt: opt, log: log}
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if err == nil || !errors.As(err, &ee) {
		return 0
	}
	return ee.ExitCode()
}

func (d *Daemon) statePath() string {
	if d.opt.UpdateState != "" {
		return d.opt.UpdateState
	}
	if d.opt.Heartbeat == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(d.opt.Heartbeat), "update.json")
}

func (d *Daemon) binary() string {
	if d.opt.Binary != "" {
		return d.opt.Binary
	}
	if len(d.opt.Command) > 0 {
		return d.opt.Command[0]
	}
	return ""
}

// noteCrash counts an exit toward rollback. Only a pending update rolls
// back, and only after three such exits inside the window. An exit 78
// is passed here only when the node has not been up for StableRun.
func (d *Daemon) noteCrash(now time.Time) bool {
	st, err := update.Load(d.statePath())
	if err != nil || st.Pending == nil {
		return false
	}
	if d.crashSerial != st.Pending.Serial {
		d.crashes = nil
		d.crashSerial = st.Pending.Serial
	}
	window := d.opt.CrashWindow
	if window <= 0 {
		window = 2 * time.Minute
	}
	keep := d.crashes[:0]
	for _, at := range d.crashes {
		if now.Sub(at) <= window {
			keep = append(keep, at)
		}
	}
	keep = append(keep, now)
	d.crashes = keep
	return len(d.crashes) >= 3
}

func (d *Daemon) rollback() error {
	if err := update.Rollback(d.binary()); err != nil {
		return err
	}
	return update.MarkFailed(d.statePath())
}

func (d *Daemon) hasPending() bool {
	st, err := update.Load(d.statePath())
	return err == nil && st.Pending != nil
}

// restoreMissing puts <path>.prev back when path is gone, so a swap that
// died between its two renames can still be started.
func (d *Daemon) restoreMissing(path string) {
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		d.log.Warn("update rollback", "word", "rollback")
		return
	}
	if err := update.RestorePrev(path); err != nil && !os.IsNotExist(err) {
		d.log.Warn("update rollback", "word", "rollback")
	}
}

// replaceSelf re-execs the daemon so it and the node both run the new
// binary. A nil Replace in tests means the real exec.
func (d *Daemon) replaceSelf() error {
	if d.opt.Replace != nil {
		return d.opt.Replace()
	}
	exe, err := update.CurrentExe()
	if err != nil {
		return err
	}
	return update.Replace(exe, os.Args, os.Environ())
}

func (d *Daemon) next(b time.Duration) time.Duration {
	b *= 2
	if b > d.opt.MaxBackoff {
		b = d.opt.MaxBackoff
	}
	return b
}

// Run supervises until ctx ends, then stops the node and returns nil.
func (d *Daemon) Run(ctx context.Context) error {
	backoff := d.opt.MinBackoff
	reason := ""
	for {
		started := time.Now()
		cmd, done, err := d.start(reason)
		if err != nil {
			d.log.Error("node start failed", "err", err.Error())
			if d.hasPending() {
				if rbErr := d.rollback(); rbErr != nil {
					d.log.Warn("update rollback", "word", "rollback")
				} else if d.replaceSelf() == nil {
					return nil
				}
			}
			reason = "start-failed"
		} else {
			d.log.Info("node started", "pid", cmd.Process.Pid, "restart_reason", reason)
			why := d.supervise(ctx, cmd, done, started)
			if why == "" {
				d.log.Info("daemon stopping")
				return nil
			}
			reason = why
			d.log.Warn("node down", "reason", why, "pid", cmd.Process.Pid, "uptime_s", int(time.Since(started)/time.Second))
		}
		if time.Since(started) >= d.opt.StableRun {
			backoff = d.opt.MinBackoff
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = d.next(backoff)
	}
}

func (d *Daemon) start(reason string) (*exec.Cmd, chan error, error) {
	d.restoreMissing(d.binary())
	if len(d.opt.Command) > 0 && d.opt.Command[0] != d.binary() {
		d.restoreMissing(d.opt.Command[0])
	}
	args := append([]string{}, d.opt.Command[1:]...)
	if reason != "" {
		args = append(args, "--restarted", reason)
	}
	cmd := exec.Command(d.opt.Command[0], args...)
	cmd.Env = append(os.Environ(), "TETHER_SUPERVISED=1")
	cmd.Stdout, cmd.Stderr = d.opt.Output, d.opt.Output
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd, done, nil
}

// supervise returns "exit" or "stale" when the node must be restarted, or ""
// once ctx has ended and the node was stopped.
func (d *Daemon) supervise(ctx context.Context, cmd *exec.Cmd, done chan error, started time.Time) string {
	t := time.NewTicker(d.opt.Check)
	defer t.Stop()
	hb := newHeartbeat(started, d.opt.Stale)
	for {
		select {
		case err := <-done:
			if exitCode(err) == update.ExitRestart {
				// A 78 before StableRun, while an update is pending, is a
				// new binary that never stayed up. It counts with the
				// other crashes and is restarted here so the count is
				// kept. A 78 after a stable run is the update itself.
				early := time.Since(started) < d.opt.StableRun
				if early && d.noteCrash(time.Now()) {
					if err := d.rollback(); err != nil {
						d.log.Warn("update rollback", "word", "rollback")
						return "exit"
					}
					if d.replaceSelf() == nil {
						return ""
					}
					return "exit"
				}
				if early && d.hasPending() {
					return "exit"
				}
				if d.replaceSelf() == nil {
					return ""
				}
				return "exit"
			}
			if d.noteCrash(time.Now()) {
				if err := d.rollback(); err != nil {
					d.log.Warn("update rollback", "word", "rollback")
					return "exit"
				}
				if d.replaceSelf() == nil {
					return ""
				}
				return "exit"
			}
			return "exit"
		case <-ctx.Done():
			d.stop(cmd, done)
			return ""
		case <-t.C:
			var mtime time.Time
			if fi, err := os.Stat(d.opt.Heartbeat); err == nil {
				mtime = fi.ModTime()
			}
			if hb.stale(time.Now(), mtime) {
				d.stop(cmd, done)
				return "stale"
			}
		}
	}
}

// heartbeat judges the node's heartbeat file on the daemon's own monotonic
// clock: the node is alive while the daemon has seen the file's mtime change
// within the stale window. The mtime is wall-clock time, which jumps ahead
// over a sleep, so it is only ever compared with the previous mtime.
type heartbeat struct {
	window time.Duration
	mtime  time.Time // heartbeat mtime last seen
	seen   time.Time // when the daemon saw it change, started the node or woke
	last   time.Time // previous check
}

func newHeartbeat(started time.Time, window time.Duration) *heartbeat {
	return &heartbeat{window: window, seen: started, last: started}
}

// stale takes the time of a check and the heartbeat mtime (zero when the
// file is missing). A check that comes more than half the window after the
// previous one means the daemon itself did not run: the machine slept (Go's
// monotonic clock runs on through sleep on Windows) or the process was
// suspended. The node did not run either, so its window starts over.
func (h *heartbeat) stale(now, mtime time.Time) bool {
	if now.Sub(h.last) > h.window/2 {
		h.seen = now
	}
	h.last = now
	if !mtime.IsZero() && !mtime.Equal(h.mtime) {
		h.mtime, h.seen = mtime, now
	}
	return now.Sub(h.seen) > h.window
}

func (d *Daemon) stop(cmd *exec.Cmd, done chan error) {
	_ = cmd.Process.Kill()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		d.log.Warn("node did not exit after kill", "pid", cmd.Process.Pid)
	}
}
